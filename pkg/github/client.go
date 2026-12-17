package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
	altshiftHttpErrors "github.com/altshiftab/utils_go/pkg/http/errors"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
	altshiftHttpUtils "github.com/altshiftab/utils_go/pkg/http/utils"

	"github.com/Motmedel/github_osint/pkg/github/github_config"
	"github.com/Motmedel/github_osint/pkg/github/types/branch"
	"github.com/Motmedel/github_osint/pkg/github/types/commit"
	"github.com/Motmedel/github_osint/pkg/github/types/repository"
)

const perPageParameter = "per_page"

const MaxNumResultsPerPage = 100

// MaxNumSearchResults is how many results GitHub serves of a search, however many match.
const MaxNumSearchResults = 1000

var defaultBaseUrl = &url.URL{
	Scheme: "https",
	Host:   "api.github.com",
}

type Client struct {
	baseUrl *url.URL
	config  *github_config.Config

	searchMutex sync.Mutex
	// nextSearch is when the next search request may start.
	nextSearch time.Time
}

// waitForSearch returns when the next search request may be made, which is the configured interval after the last
// one started, or with the context's error if it ends first.
func (c *Client) waitForSearch(ctx context.Context) error {
	c.searchMutex.Lock()
	now := time.Now()
	start := now
	if c.nextSearch.After(now) {
		start = c.nextSearch
	}
	c.nextSearch = start.Add(c.config.SearchInterval)
	c.searchMutex.Unlock()

	if start.Equal(now) {
		return nil
	}

	timer := time.NewTimer(start.Sub(now))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("context err: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func NewClient(options ...github_config.Option) *Client {
	return NewClientWithBaseUrl(defaultBaseUrl, options...)
}

func NewClientWithBaseUrl(baseUrl *url.URL, options ...github_config.Option) *Client {
	u := *baseUrl
	u.Path = "/"

	return &Client{baseUrl: &u, config: github_config.New(options...)}
}

// ListRepositories fetches all repositories for a given username, handling pagination.
func (c *Client) ListRepositories(ctx context.Context, username string, options ...fetch_config.Option) ([]*repository.Repository, error) {
	if username == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("username"))
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context err: %w", err)
	}

	var allRepositories []*repository.Repository

	for pageNumber := 1; ; pageNumber++ {
		u := *c.baseUrl
		u.Path += "users/" + url.PathEscape(username) + "/repos"
		u.RawQuery = url.Values{
			perPageParameter: {strconv.Itoa(MaxNumResultsPerPage)},
			"page":           {strconv.Itoa(pageNumber)},
		}.Encode()
		urlString := u.String()

		fetchOptions := slices.Concat(c.config.FetchOptions, options)
		_, repositories, err := altshiftHttpUtils.FetchJson[[]*repository.Repository](ctx, urlString, fetchOptions...)
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("fetch json: %w", err), urlString)
		}

		allRepositories = append(allRepositories, repositories...)

		if len(repositories) < MaxNumResultsPerPage {
			break
		}
	}

	return allRepositories, nil
}

// ListBranches fetches all branch names for a given repository, handling pagination.
func (c *Client) ListBranches(ctx context.Context, fullName string, options ...fetch_config.Option) ([]*branch.Branch, error) {
	if fullName == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("full name"))
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context err: %w", err)
	}

	var allBranches []*branch.Branch

	for pageNumber := 1; ; pageNumber++ {
		u := *c.baseUrl
		u.Path += "repos/" + fullName + "/branches"
		u.RawQuery = url.Values{
			perPageParameter: {strconv.Itoa(MaxNumResultsPerPage)},
			"page":           {strconv.Itoa(pageNumber)},
		}.Encode()
		urlString := u.String()

		fetchOptions := slices.Concat(c.config.FetchOptions, options)
		_, branches, err := altshiftHttpUtils.FetchJson[[]*branch.Branch](ctx, urlString, fetchOptions...)
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("fetch json: %w", err), urlString)
		}

		allBranches = append(allBranches, branches...)

		if len(branches) < MaxNumResultsPerPage {
			break
		}
	}

	return allBranches, nil
}

// ListCommits fetches commits for a given repository and branch, handling pagination.
// If since is non-empty, only commits after that date are returned (ISO 8601 format).
// Returns nil, nil if the repository has no commits (HTTP 409).
func (c *Client) ListCommits(ctx context.Context, fullName string, branchName string, since string, options ...fetch_config.Option) ([]*commit.Commit, error) {
	if fullName == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("full name"))
	}
	if branchName == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("branch name"))
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context err: %w", err)
	}

	var allCommits []*commit.Commit

	for pageNumber := 1; ; pageNumber++ {
		u := *c.baseUrl
		u.Path += "repos/" + fullName + "/commits"

		query := url.Values{
			perPageParameter: {strconv.Itoa(MaxNumResultsPerPage)},
			"page":           {strconv.Itoa(pageNumber)},
			"sha":            {branchName},
		}
		if since != "" {
			query.Set("since", since)
		}

		u.RawQuery = query.Encode()
		urlString := u.String()

		fetchOptions := slices.Concat(
			c.config.FetchOptions,
			options,
			[]fetch_config.Option{fetch_config.WithSkipErrorOnStatus(true)},
		)

		response, commits, err := altshiftHttpUtils.FetchJson[[]*commit.Commit](ctx, urlString, fetchOptions...)
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("fetch json: %w", err), urlString)
		}

		// HTTP 409 means the repository has no commits.
		if response != nil && response.StatusCode == http.StatusConflict {
			return nil, nil
		}

		if response != nil && response.StatusCode/100 != 2 {
			return nil, altshiftErrors.New(
				&altshiftHttpErrors.Non2xxStatusCodeError{StatusCode: response.StatusCode},
				urlString,
			)
		}

		allCommits = append(allCommits, commits...)

		if len(commits) < MaxNumResultsPerPage {
			break
		}
	}

	return allCommits, nil
}

// SearchCommits fetches the commits matching a query in GitHub's commit search syntax, handling pagination. The search
// covers default branches only, and GitHub serves at most MaxNumSearchResults of the matches; the result's TotalCount
// says how many there are. Search requests are spaced by the configured interval, across calls.
func (c *Client) SearchCommits(ctx context.Context, query string, options ...fetch_config.Option) (*commit.SearchResult, error) {
	if query == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("query"))
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context err: %w", err)
	}

	result := &commit.SearchResult{}

	for pageNumber := 1; ; pageNumber++ {
		u := *c.baseUrl
		u.Path += "search/commits"
		u.RawQuery = url.Values{
			"q":              {query},
			perPageParameter: {strconv.Itoa(MaxNumResultsPerPage)},
			"page":           {strconv.Itoa(pageNumber)},
		}.Encode()
		urlString := u.String()

		if err := c.waitForSearch(ctx); err != nil {
			return nil, err
		}

		fetchOptions := slices.Concat(c.config.FetchOptions, options)
		_, page, err := altshiftHttpUtils.FetchJson[*commit.SearchPage](ctx, urlString, fetchOptions...)
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("fetch json: %w", err), urlString)
		}
		if page == nil {
			return nil, altshiftErrors.NewWithTrace(nil_error.New("search page"), urlString)
		}

		result.TotalCount = page.TotalCount
		result.Incomplete = result.Incomplete || page.IncompleteResults
		result.Items = append(result.Items, page.Items...)

		// A page past the last one GitHub serves is answered with 422.
		if len(page.Items) < MaxNumResultsPerPage || len(result.Items) >= min(page.TotalCount, MaxNumSearchResults) {
			break
		}
	}

	return result, nil
}

// ListRepositories fetches all repositories, ignoring a non-2xx status code, which may occur if the user does not
// exist.
func (c *Client) ListRepositoriesIgnoreError(ctx context.Context, username string, options ...fetch_config.Option) ([]*repository.Repository, error) {
	repositories, err := c.ListRepositories(ctx, username, options...)
	if err != nil {
		if errors.Is(err, altshiftHttpErrors.ErrNon2xxStatusCode) {
			return nil, nil
		}
		return nil, err
	}

	return repositories, nil
}
