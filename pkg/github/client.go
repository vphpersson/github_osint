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
	return c.ListCommitsFunc(ctx, fullName, branchName, since, nil, options...)
}

// ListCommitsFunc is ListCommits with the commits also handed to onCommits, where that is given, a page at a time as
// GitHub serves them, rather than only once the last has been fetched. The calls are made one at a time, on the
// calling goroutine.
func (c *Client) ListCommitsFunc(
	ctx context.Context,
	fullName string,
	branchName string,
	since string,
	onCommits func(commits []*commit.Commit),
	options ...fetch_config.Option,
) ([]*commit.Commit, error) {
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
		if onCommits != nil && len(commits) != 0 {
			onCommits(commits)
		}

		if len(commits) < MaxNumResultsPerPage {
			break
		}
	}

	return allCommits, nil
}

// DateQualifier names the date a commit search is ordered and narrowed by.
type DateQualifier string

const (
	AuthorDate    DateQualifier = "author-date"
	CommitterDate DateQualifier = "committer-date"
)

// date returns the date of a search item that the qualifier is about.
func (qualifier DateQualifier) date(item *commit.SearchItem) (time.Time, bool) {
	if item == nil || item.Commit == nil {
		return time.Time{}, false
	}

	who := item.Commit.Author
	if qualifier == CommitterDate {
		who = item.Commit.Committer
	}
	if who == nil {
		return time.Time{}, false
	}

	date, err := time.Parse(time.RFC3339, who.Date)
	if err != nil {
		return time.Time{}, false
	}

	return date, true
}

// SearchCommits fetches the commits matching a query in GitHub's commit search syntax, handling pagination. The search
// covers default branches only, and GitHub serves at most MaxNumSearchResults of the matches; the result's TotalCount
// says how many there are. Search requests are spaced by the configured interval, across calls.
func (c *Client) SearchCommits(ctx context.Context, query string, options ...fetch_config.Option) (*commit.SearchResult, error) {
	return c.searchCommits(ctx, query, "", nil, options...)
}

// searchCommits is SearchCommits with the matches oldest first by the date a qualifier names, where one is given,
// and each page handed to onPage, where that is given, as it arrives.
func (c *Client) searchCommits(
	ctx context.Context,
	query string,
	sort DateQualifier,
	onPage func(items []*commit.SearchItem),
	options ...fetch_config.Option,
) (*commit.SearchResult, error) {
	if query == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("query"))
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context err: %w", err)
	}

	result := &commit.SearchResult{}

	for pageNumber := 1; ; pageNumber++ {
		values := url.Values{
			"q":              {query},
			perPageParameter: {strconv.Itoa(MaxNumResultsPerPage)},
			"page":           {strconv.Itoa(pageNumber)},
		}
		if sort != "" {
			values.Set("sort", string(sort))
			values.Set("order", "asc")
		}

		u := *c.baseUrl
		u.Path += "search/commits"
		u.RawQuery = values.Encode()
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
		if onPage != nil {
			onPage(page.Items)
		}

		// A page past the last one GitHub serves is answered with 422.
		if len(page.Items) < MaxNumResultsPerPage || len(result.Items) >= min(page.TotalCount, MaxNumSearchResults) {
			break
		}
	}

	return result, nil
}

// SearchAllCommits fetches the commits matching a query beyond the MaxNumSearchResults GitHub serves of one search.
// It takes them oldest first by the date the qualifier names and, when a search is cut short, searches again from the
// date of the last commit it got, until one is not cut short. It stops once it has limit commits, where limit is
// positive: an address may have more commits than can be waited for.
//
// More commits in one second than GitHub serves of a search cannot be told apart by date, so the rest of that second
// is passed over, which the result's Skipped says.
func (c *Client) SearchAllCommits(
	ctx context.Context,
	query string,
	qualifier DateQualifier,
	limit int,
	options ...fetch_config.Option,
) (*commit.SearchResult, error) {
	return c.SearchAllCommitsFunc(ctx, query, qualifier, limit, nil, options...)
}

// SearchAllCommitsFunc is SearchAllCommits with the commits also handed to onItems, where that is given, a page at a
// time as GitHub serves them, rather than only once the last has been fetched. Together the calls get exactly the
// commits of the result: each once, and none past limit. They are made one at a time, on the calling goroutine.
func (c *Client) SearchAllCommitsFunc(
	ctx context.Context,
	query string,
	qualifier DateQualifier,
	limit int,
	onItems func(items []*commit.SearchItem),
	options ...fetch_config.Option,
) (*commit.SearchResult, error) {
	if query == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("query"))
	}
	if qualifier == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("qualifier"))
	}

	type key struct {
		repository string
		sha        string
	}

	result := &commit.SearchResult{}
	seen := make(map[key]struct{})

	// A round starts at the second the one before it ended in, so it begins with commits already had.
	add := func(items []*commit.SearchItem) {
		numBefore := len(result.Items)
		for _, item := range items {
			if item == nil {
				continue
			}

			itemKey := key{sha: item.Sha}
			if item.Repository != nil {
				itemKey.repository = item.Repository.FullName
			}
			if _, ok := seen[itemKey]; ok {
				continue
			}
			seen[itemKey] = struct{}{}

			result.Items = append(result.Items, item)
		}

		if onItems == nil {
			return
		}
		end := len(result.Items)
		if limit > 0 {
			end = min(end, limit)
		}
		if numBefore < end {
			onItems(result.Items[numBefore:end:end])
		}
	}

	var from time.Time
	var roundsWithoutNew int
	for round := 0; ; round++ {
		roundQuery := query
		if round != 0 {
			roundQuery += " " + string(qualifier) + ":>=" + from.UTC().Format(time.RFC3339)
		}

		numBefore := len(result.Items)

		roundResult, err := c.searchCommits(ctx, roundQuery, qualifier, add, options...)
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("search commits: %w", err), roundQuery)
		}

		if round == 0 {
			result.TotalCount = roundResult.TotalCount
		}
		result.Incomplete = result.Incomplete || roundResult.Incomplete

		if limit > 0 && len(result.Items) >= limit {
			result.Limited = len(result.Items) > limit || len(roundResult.Items) < roundResult.TotalCount
			result.Items = result.Items[:limit]

			return result, nil
		}

		if len(roundResult.Items) == 0 || len(roundResult.Items) >= roundResult.TotalCount {
			return result, nil
		}

		// One round of nothing new is a second holding more than a search serves, which the next round steps past.
		// Two on end is a search that does not narrow or order as asked, which would never finish.
		if len(result.Items) == numBefore {
			roundsWithoutNew++
		} else {
			roundsWithoutNew = 0
		}
		if roundsWithoutNew > 1 {
			result.Skipped = true

			return result, nil
		}

		last, ok := qualifier.date(roundResult.Items[len(roundResult.Items)-1])
		if !ok {
			result.Skipped = true

			return result, nil
		}
		last = last.Truncate(time.Second)

		if round != 0 && !last.After(from) {
			// The whole round was within one second, so asking from it again would go nowhere.
			result.Skipped = true
			last = from.Add(time.Second)
		}
		from = last
	}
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
