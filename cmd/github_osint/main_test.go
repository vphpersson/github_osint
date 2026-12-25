package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery/bigquery_config"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	altshiftHttpErrors "github.com/altshiftab/utils_go/pkg/http/errors"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"

	"github.com/Motmedel/github_osint/pkg/domain_search"
	"github.com/Motmedel/github_osint/pkg/github"
	"github.com/Motmedel/github_osint/pkg/github/github_config"
	"github.com/Motmedel/github_osint/pkg/github/types/commit"
	"github.com/Motmedel/github_osint/pkg/github/types/repository"
)

var errTest = errors.New("test")

// wrapLikeProcessRepository wraps err the way the call chain from main down to the fetch does.
func wrapLikeProcessRepository(err error) error {
	return altshiftErrors.New(
		fmt.Errorf(
			"process repository: %w",
			fmt.Errorf("list branches: %w", altshiftErrors.New(fmt.Errorf("fetch json: %w", err))),
		),
	)
}

func TestIsBlockedRepository(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{name: "nil"},
		{name: "unrelated error", err: errTest},
		{
			name:     "blocked",
			err:      wrapLikeProcessRepository(&altshiftHttpErrors.Non2xxStatusCodeError{StatusCode: http.StatusUnavailableForLegalReasons}),
			expected: true,
		},
		{
			name:     "bare blocked",
			err:      &altshiftHttpErrors.Non2xxStatusCodeError{StatusCode: http.StatusUnavailableForLegalReasons},
			expected: true,
		},
		{
			name: "other status code",
			err:  wrapLikeProcessRepository(&altshiftHttpErrors.Non2xxStatusCodeError{StatusCode: http.StatusNotFound}),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := isBlockedRepository(testCase.err); got != testCase.expected {
				t.Errorf("isBlockedRepository() = %v, expected %v", got, testCase.expected)
			}
		})
	}
}

func TestEmailSearches(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		emailAddress  string
		expected      []string
		expectedError bool
	}{
		{name: "bare address", emailAddress: "user@example.com", expected: []string{"author-email:user@example.com", "committer-email:user@example.com"}},
		{name: "plus tag", emailAddress: "user+tag@example.com", expected: []string{"author-email:user+tag@example.com", "committer-email:user+tag@example.com"}},
		{
			name:         "noreply address",
			emailAddress: "1234+user@users.noreply.example.net",
			expected:     []string{"author-email:1234+user@users.noreply.example.net", "committer-email:1234+user@users.noreply.example.net"},
		},
		{name: "empty", expectedError: true},
		{name: "no domain", emailAddress: "user", expectedError: true},
		{name: "domain only", emailAddress: "@example.com", expectedError: true},
		{name: "another qualifier", emailAddress: "user@example.com repo:owner/name", expectedError: true},
		{name: "display name", emailAddress: "User <user@example.com>", expectedError: true},
		{name: "angle brackets", emailAddress: "<user@example.com>", expectedError: true},
		{name: "quoted space", emailAddress: `"a b"@example.com`, expectedError: true},
		{name: "trailing space", emailAddress: "user@example.com ", expectedError: true},
		{name: "trailing newline", emailAddress: "user@example.com\n", expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			searches, err := emailSearches(testCase.emailAddress)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("emailSearches() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if err != nil && !errors.Is(err, altshiftErrors.ErrValidationError) {
				t.Errorf("emailSearches() error = %v, expected a validation error", err)
			}

			var got []string
			var qualifiers []github.DateQualifier
			for _, search := range searches {
				got = append(got, search.query)
				qualifiers = append(qualifiers, search.qualifier)
			}
			if !slices.Equal(got, testCase.expected) {
				t.Errorf("emailSearches() queries = %q, expected %q", got, testCase.expected)
			}
			if err == nil && !slices.Equal(qualifiers, []github.DateQualifier{github.AuthorDate, github.CommitterDate}) {
				t.Errorf("emailSearches() qualifiers = %q, expected the author's date, then the committer's", qualifiers)
			}
		})
	}
}

func searchItem(fullName string, ownerLogin string, ownerType string) *commit.SearchItem {
	return &commit.SearchItem{
		Repository: &repository.Repository{
			FullName: fullName,
			Owner:    &repository.Owner{Login: ownerLogin, Type: ownerType},
		},
	}
}

func TestSearchItemLines(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                 string
		items                []*commit.SearchItem
		expectedRepositories []string
		expectedOwners       []string
	}{
		{name: "none"},
		{
			name: "sorted and each once",
			items: []*commit.SearchItem{
				searchItem("user/second", "user", "User"),
				searchItem("organization/project", "organization", "Organization"),
				searchItem("user/first", "user", "User"),
				searchItem("user/second", "user", "User"),
			},
			expectedRepositories: []string{"organization/project", "user/first", "user/second"},
			expectedOwners:       []string{"organization\tOrganization", "user\tUser"},
		},
		{
			name: "items lacking a repository or an owner",
			items: []*commit.SearchItem{
				nil,
				{},
				{Repository: &repository.Repository{}},
				{Repository: &repository.Repository{FullName: "user/first"}},
			},
			expectedRepositories: []string{"user/first"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := repositoryNames(testCase.items); !slices.Equal(got, testCase.expectedRepositories) {
				t.Errorf("repositoryNames() = %q, expected %q", got, testCase.expectedRepositories)
			}
			if got := ownerLines(testCase.items); !slices.Equal(got, testCase.expectedOwners) {
				t.Errorf("ownerLines() = %q, expected %q", got, testCase.expectedOwners)
			}
		})
	}
}

// TestSearchEmailAddressCommits checks that the commits an address only authored and those it only committed are
// both found, and that a failure of either search fails the whole.
func TestSearchEmailAddressCommits(t *testing.T) {
	t.Parallel()

	const page = `{"total_count": 1, "items": [{"repository": {"full_name": %q, "owner": {"login": %q, "type": %q}}}]}`

	testCases := []struct {
		name                 string
		responses            map[string]string
		expectedRepositories []string
		expectedOwners       []string
		expectedError        bool
	}{
		{
			name: "authored in one repository and committed in another",
			responses: map[string]string{
				"author-email:user@example.com":    fmt.Sprintf(page, "user/written", "user", "User"),
				"committer-email:user@example.com": fmt.Sprintf(page, "organization/maintained", "organization", "Organization"),
			},
			expectedRepositories: []string{"organization/maintained", "user/written"},
			expectedOwners:       []string{"organization\tOrganization", "user\tUser"},
		},
		{
			name: "authored and committed in the same repository",
			responses: map[string]string{
				"author-email:user@example.com":    fmt.Sprintf(page, "user/written", "user", "User"),
				"committer-email:user@example.com": fmt.Sprintf(page, "user/written", "user", "User"),
			},
			expectedRepositories: []string{"user/written"},
			expectedOwners:       []string{"user\tUser"},
		},
		{
			name: "the committer search fails",
			responses: map[string]string{
				"author-email:user@example.com": fmt.Sprintf(page, "user/written", "user", "User"),
			},
			expectedError: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				response, ok := testCase.responses[request.URL.Query().Get("q")]
				if !ok {
					writer.WriteHeader(http.StatusUnprocessableEntity)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				_, _ = writer.Write([]byte(response))
			}))
			t.Cleanup(server.Close)

			baseUrl, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse the server's url: %v", err)
			}

			var items []*commit.SearchItem
			err = searchEmailAddressCommits(
				t.Context(),
				github.NewClientWithBaseUrl(baseUrl, github_config.WithSearchInterval(0)),
				"user@example.com",
				0,
				func(found []*commit.SearchItem) { items = append(items, found...) },
			)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("searchEmailAddressCommits() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if testCase.expectedError {
				return
			}

			if got := repositoryNames(items); !slices.Equal(got, testCase.expectedRepositories) {
				t.Errorf("repositories = %q, expected %q", got, testCase.expectedRepositories)
			}
			if got := ownerLines(items); !slices.Equal(got, testCase.expectedOwners) {
				t.Errorf("owners = %q, expected %q", got, testCase.expectedOwners)
			}
		})
	}
}

// TestLinePrinter checks that a line is written when its first commit arrives, in the order met, and never again.
func TestLinePrinter(t *testing.T) {
	t.Parallel()

	batches := [][]*commit.SearchItem{
		{searchItem("user/second", "user", "User"), searchItem("user/second", "user", "User")},
		{searchItem("organization/project", "organization", "Organization"), searchItem("user/second", "user", "User")},
		{nil, searchItem("user/first", "user", "User")},
	}

	testCases := []struct {
		name     string
		owners   bool
		expected []string
	}{
		{
			name:     "repositories",
			expected: []string{"user/second\n", "user/second\norganization/project\n", "user/second\norganization/project\nuser/first\n"},
		},
		{
			name:     "owners",
			owners:   true,
			expected: []string{"user\tUser\n", "user\tUser\norganization\tOrganization\n", "user\tUser\norganization\tOrganization\n"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var output strings.Builder
			printer := &linePrinter{writer: &output, owners: testCase.owners}
			for index, batch := range batches {
				printer.print(batch)
				if got := output.String(); got != testCase.expected[index] {
					t.Errorf("after batch %d the output is %q, expected %q", index, got, testCase.expected[index])
				}
			}
		})
	}
}

func authoredCommit(name string, emailAddress string) *commit.Commit {
	return &commit.Commit{Commit: &commit.CommitData{Author: &commit.Author{Name: name, Email: emailAddress}}}
}

// TestAuthorPrinter checks that an author is written when its first commit arrives and never again, and that a
// repository is written whole, apart from the one before it.
func TestAuthorPrinter(t *testing.T) {
	t.Parallel()

	t.Run("authors", func(t *testing.T) {
		t.Parallel()

		steps := []struct {
			commits  []*commit.Commit
			expected string
		}{
			{
				commits:  []*commit.Commit{authoredCommit("Second", "second@example.com"), authoredCommit("Second", "second@example.com")},
				expected: "second@example.com Second\n",
			},
			{
				commits:  []*commit.Commit{nil, {}, authoredCommit("First", "first@example.com"), authoredCommit("Second", "second@example.com")},
				expected: "second@example.com Second\nfirst@example.com First\n",
			},
			{
				commits:  []*commit.Commit{authoredCommit("Other", "second@example.com")},
				expected: "second@example.com Second\nfirst@example.com First\nsecond@example.com Other\n",
			},
		}

		var output strings.Builder
		printer := &authorPrinter{writer: &output}
		for index, step := range steps {
			printer.printAuthors(step.commits)
			if got := output.String(); got != step.expected {
				t.Errorf("after step %d the output is %q, expected %q", index, got, step.expected)
			}
		}
	})

	t.Run("repositories", func(t *testing.T) {
		t.Parallel()

		steps := []struct {
			info     *RepositoryInfo
			expected string
		}{
			{
				info: &RepositoryInfo{
					Name: "tool",
					CommitAuthors: map[CommitAuthor]struct{}{
						{Name: "Second", EmailAddress: "second@example.com"}: {},
						{Name: "First", EmailAddress: "first@example.com"}:   {},
					},
				},
				expected: "tool\n----\nfirst@example.com First\nsecond@example.com Second\n",
			},
			{expected: "tool\n----\nfirst@example.com First\nsecond@example.com Second\n"},
			{
				info:     &RepositoryInfo{Name: "empty"},
				expected: "tool\n----\nfirst@example.com First\nsecond@example.com Second\n\nempty\n-----\n",
			},
		}

		var output strings.Builder
		printer := &authorPrinter{writer: &output}
		for index, step := range steps {
			printer.printRepository(step.info)
			if got := output.String(); got != step.expected {
				t.Errorf("after step %d the output is %q, expected %q", index, got, step.expected)
			}
		}
	})
}

// TestProcessRepository checks that the commits of every branch are handed over a page at a time, and that the
// authors returned are those of the commits handed over.
func TestProcessRepository(t *testing.T) {
	t.Parallel()

	const numCommits = 250

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")

		if strings.HasSuffix(request.URL.Path, "/branches") {
			_, _ = writer.Write([]byte(`[{"name": "main"}, {"name": "other"}]`))
			return
		}

		query := request.URL.Query()
		var pageNumber int
		_, _ = fmt.Sscan(query.Get("page"), &pageNumber)

		// Not the name as sent: nothing of the request goes into the response.
		branchName := "other"
		if query.Get("sha") == "main" {
			branchName = "main"
		}

		var commits []string
		for index := (pageNumber - 1) * github.MaxNumResultsPerPage; index < min(pageNumber*github.MaxNumResultsPerPage, numCommits); index++ {
			commits = append(commits, fmt.Sprintf(
				`{"commit": {"author": {"name": "User", "email": "%s-%d@example.com"}}}`, branchName, index%7,
			))
		}
		_, _ = writer.Write([]byte("[" + strings.Join(commits, ",") + "]"))
	}))
	t.Cleanup(server.Close)

	baseUrl, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse the server's url: %v", err)
	}

	var calls int
	var output strings.Builder
	printer := &authorPrinter{writer: &output}

	info, err := processRepository(
		t.Context(),
		github.NewClientWithBaseUrl(baseUrl),
		&repository.Repository{Name: "repository", FullName: "user/repository", Owner: &repository.Owner{Login: "user"}},
		func(commits []*commit.Commit) {
			calls++
			if len(commits) == 0 || len(commits) > github.MaxNumResultsPerPage {
				t.Errorf("handed %d commits at once, expected 1 to %d", len(commits), github.MaxNumResultsPerPage)
			}
			printer.printAuthors(commits)
		},
	)
	if err != nil {
		t.Fatalf("processRepository(): %v", err)
	}

	// Three pages a branch.
	if calls != 6 {
		t.Errorf("the commits were handed over in %d calls, expected 6", calls)
	}

	printed := strings.Fields(strings.ReplaceAll(output.String(), " User", ""))
	slices.Sort(printed)

	var returned []string
	for author := range info.CommitAuthors {
		returned = append(returned, author.EmailAddress)
	}
	slices.Sort(returned)

	if len(returned) != 14 || !slices.Equal(printed, returned) {
		t.Errorf("printed %q, returned %q, expected the same 14 authors", printed, returned)
	}
}

func TestMatchPrinter(t *testing.T) {
	t.Parallel()

	day := time.Date(2015, time.June, 15, 13, 0, 0, 0, time.UTC)
	pages := [][]*domain_search.Match{
		{
			{
				Repository:   "organization/first",
				Role:         "author",
				EmailAddress: "0123abc@example.com",
				Name:         "User\tName",
				Pushers:      []string{"pusher", "other-pusher"},
				Commits:      2,
				First:        day,
				Last:         day.AddDate(0, 1, 0),
			},
			nil,
			{Repository: "organization/first", Role: "committer", EmailAddress: "0123abc@example.com", Commits: 1},
			{Role: "author", EmailAddress: "4567def@example.com", Name: "Line\nBreak\x1b[2J\x07", Commits: 3, First: day, Last: day},
		},
		{
			{Repository: "user/second", Role: "author", EmailAddress: "0123abc@example.com", Commits: 1},
			{Repository: "organization/first", Role: "author", EmailAddress: "89ab@example.com", Commits: 1},
		},
	}

	testCases := []struct {
		name            string
		details         bool
		expected        string
		expectedUnnamed int
	}{
		{
			name:            "repositories, each once",
			expected:        "organization/first\nuser/second\n",
			expectedUnnamed: 1,
		},
		{
			name:    "details, every match",
			details: true,
			expected: "organization/first\tauthor\t0123abc@example.com\tUser Name\tpusher,other-pusher\t2\t2015-06-15\t2015-07-15\n" +
				"organization/first\tcommitter\t0123abc@example.com\t\t\t1\t\t\n" +
				"?\tauthor\t4567def@example.com\tLine Break [2J\t\t3\t2015-06-15\t2015-06-15\n" +
				"user/second\tauthor\t0123abc@example.com\t\t\t1\t\t\n" +
				"organization/first\tauthor\t89ab@example.com\t\t\t1\t\t\n",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var output bytes.Buffer
			printer := &matchPrinter{writer: &output, details: testCase.details}
			for _, page := range pages {
				printer.print(page)
			}

			if output.String() != testCase.expected {
				t.Errorf("output = %q, expected %q", output.String(), testCase.expected)
			}
			if printer.unnamed != testCase.expectedUnnamed {
				t.Errorf("unnamed = %d, expected %d", printer.unnamed, testCase.expectedUnnamed)
			}
		})
	}
}

func TestNewDomainSearch(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		domain        string
		dataset       string
		periods       string
		expectedError bool
	}{
		{name: "commits", domain: "example.com", dataset: "commits"},
		{name: "commits take no periods", domain: "example.com", dataset: "commits", periods: "never"},
		{name: "archive", domain: "example.com", dataset: "archive", periods: "2011-2015"},
		{name: "archive with no periods", domain: "example.com", dataset: "archive", expectedError: true},
		{name: "archive with no domain name", domain: "example", dataset: "archive", periods: "2015", expectedError: true},
		{name: "commits with no domain name", domain: "example", dataset: "commits", expectedError: true},
		{name: "another dataset", domain: "example.com", dataset: "issues", expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			search, err := newDomainSearch(testCase.domain, testCase.dataset, testCase.periods)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("newDomainSearch() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if testCase.expectedError {
				if !errors.Is(err, altshiftErrors.ErrValidationError) {
					t.Errorf("error = %v, expected a validation error", err)
				}
				return
			}
			if search == nil {
				t.Error("no search")
			}
		})
	}
}

// TestSearchDomain checks that a search is run only when it is no dry run, scans no more than the limit, is free where
// that is asked for, and has been said yes to, since running it is what costs.
func TestSearchDomain(t *testing.T) {
	t.Parallel()

	const result = `{"jobComplete":true,"totalBytesProcessed":"1","schema":{"fields":[{"name":"repository"},{"name":"role"},` +
		`{"name":"email"},{"name":"name"},{"name":"pushers"},{"name":"commits"},{"name":"first"},{"name":"last"}]},` +
		`"rows":[{"f":[{"v":"user/repository"},{"v":"author"},{"v":"0123abc@example.com"},{"v":"User"},{"v":""},` +
		`{"v":"1"},{"v":"1.4E9"},{"v":"1.4E9"}]}]}`

	// usedBytes that leave 124.8 GB of the free tebibyte, as a job the project ran earlier in the month.
	const mostlyUsed = "974709063680"

	testCases := []struct {
		name             string
		scanBytes        string
		maxScanGigabytes int
		dryRun           bool
		freeOnly         bool
		assumeYes        bool
		// answer is what is typed at the question, and usedBytes what the month's queries have been billed for.
		answer         string
		usedBytes      string
		refuseEstimate bool
		refuseJobs     bool
		expectedRuns   int
		expectedAsked  bool
		expectedOutput string
		expectedError  error
	}{
		{
			name:             "within the limit, said yes to",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			answer:           "y\n",
			expectedRuns:     1,
			expectedAsked:    true,
			expectedOutput:   "user/repository\n",
		},
		{
			name:             "a whole word for an answer",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			answer:           " YES \n",
			expectedRuns:     1,
			expectedAsked:    true,
			expectedOutput:   "user/repository\n",
		},
		{
			name:             "said no to",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			answer:           "n\n",
			expectedAsked:    true,
		},
		{
			name:             "an empty answer",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			answer:           "\n",
			expectedAsked:    true,
		},
		{
			name:             "no answer to read",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			expectedAsked:    true,
		},
		{
			name:             "another answer",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			answer:           "yep\n",
			expectedAsked:    true,
		},
		{
			name:             "not asked",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			assumeYes:        true,
			expectedRuns:     1,
			expectedOutput:   "user/repository\n",
		},
		{
			name:             "at the limit",
			scanBytes:        "150000000000",
			maxScanGigabytes: 150,
			assumeYes:        true,
			expectedRuns:     1,
			expectedOutput:   "user/repository\n",
		},
		{
			name:             "beyond the limit, whatever the answer",
			scanBytes:        "150000000001",
			maxScanGigabytes: 150,
			assumeYes:        true,
			expectedError:    errScanLimitExceeded,
		},
		{
			name:             "dry run",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			dryRun:           true,
			assumeYes:        true,
		},
		{
			name:             "dry run beyond the limit",
			scanBytes:        "772000000000",
			maxScanGigabytes: 150,
			dryRun:           true,
			assumeYes:        true,
		},
		{
			name:             "the estimate fails",
			maxScanGigabytes: 150,
			assumeYes:        true,
			refuseEstimate:   true,
			expectedError:    altshiftHttpErrors.ErrNon2xxStatusCode,
		},
		{
			name:             "free only, and free",
			scanBytes:        "124802564096",
			maxScanGigabytes: 150,
			freeOnly:         true,
			assumeYes:        true,
			usedBytes:        mostlyUsed,
			expectedRuns:     1,
			expectedOutput:   "user/repository\n",
		},
		{
			name:             "free only, and a byte beyond what is left",
			scanBytes:        "124802564097",
			maxScanGigabytes: 150,
			freeOnly:         true,
			assumeYes:        true,
			usedBytes:        mostlyUsed,
			expectedError:    errNotFree,
		},
		{
			name:             "not free, but not asked to be",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			assumeYes:        true,
			usedBytes:        mostlyUsed,
			expectedRuns:     1,
			expectedOutput:   "user/repository\n",
		},
		{
			name:             "free only, with what is left unknown",
			scanBytes:        "1",
			maxScanGigabytes: 150,
			freeOnly:         true,
			assumeYes:        true,
			refuseJobs:       true,
			expectedError:    altshiftHttpErrors.ErrNon2xxStatusCode,
		},
		{
			name:             "what is left unknown, and still asked",
			scanBytes:        "137800000000",
			maxScanGigabytes: 150,
			answer:           "y\n",
			refuseJobs:       true,
			expectedRuns:     1,
			expectedAsked:    true,
			expectedOutput:   "user/repository\n",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var mutex sync.Mutex
			var runs int
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/json")

				if strings.HasSuffix(request.URL.Path, "/jobs") {
					if testCase.refuseJobs {
						writer.WriteHeader(http.StatusForbidden)
						return
					}
					usedBytes := testCase.usedBytes
					if usedBytes == "" {
						usedBytes = "0"
					}
					_, _ = writer.Write([]byte(`{"jobs":[{"statistics":{"query":{"totalBytesBilled":"` + usedBytes + `"}}}]}`))
					return
				}

				data, _ := io.ReadAll(request.Body)
				var body map[string]any
				_ = json.Unmarshal(data, &body)

				if body["dryRun"] == true {
					if testCase.refuseEstimate {
						writer.WriteHeader(http.StatusForbidden)
						return
					}
					_, _ = writer.Write([]byte(`{"jobComplete":true,"totalBytesProcessed":"` + testCase.scanBytes + `"}`))
					return
				}

				mutex.Lock()
				runs++
				mutex.Unlock()
				_, _ = writer.Write([]byte(result))
			}))
			t.Cleanup(server.Close)

			baseUrl, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse the server's url: %v", err)
			}
			searcher := &domain_search.Searcher{
				Client: bigquery.NewClient(
					bigquery_config.WithBaseUrl(baseUrl),
					bigquery_config.WithFetchOptions(fetch_config.WithHttpClient(server.Client())),
				),
				Project: "test-project",
			}

			search, err := newDomainSearch("example.com", domain_search.DatasetCommits, "")
			if err != nil {
				t.Fatalf("newDomainSearch() error = %v", err)
			}

			var output, question bytes.Buffer
			err = searchDomain(
				t.Context(),
				searcher,
				search,
				&domainSearchOptions{
					maxScanGigabytes: testCase.maxScanGigabytes,
					dryRun:           testCase.dryRun,
					freeOnly:         testCase.freeOnly,
					assumeYes:        testCase.assumeYes,
					answers:          strings.NewReader(testCase.answer),
					question:         &question,
					now:              time.Date(2026, time.December, 25, 14, 0, 0, 0, time.UTC),
				},
				&matchPrinter{writer: &output},
			)
			if testCase.expectedError != nil {
				if !errors.Is(err, testCase.expectedError) {
					t.Errorf("searchDomain() error = %v, expected %v", err, testCase.expectedError)
				}
			} else if err != nil {
				t.Errorf("searchDomain() error = %v", err)
			}

			if runs != testCase.expectedRuns {
				t.Errorf("the search was run %d times, expected %d", runs, testCase.expectedRuns)
			}
			if asked := strings.Contains(question.String(), "Run the search? [y/N]"); asked != testCase.expectedAsked {
				t.Errorf("asked = %t (%q), expected %t", asked, question.String(), testCase.expectedAsked)
			}
			if output.String() != testCase.expectedOutput {
				t.Errorf("output = %q, expected %q", output.String(), testCase.expectedOutput)
			}
		})
	}
}

// TestCheckDomainOptions checks that periods are refused for the dataset that would pass them over and search all
// of itself instead.
func TestCheckDomainOptions(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		dataset          string
		periodsGiven     bool
		maxScanGigabytes int
		expectedError    bool
	}{
		{name: "commits", dataset: "commits", maxScanGigabytes: 150},
		{name: "archive with its default periods", dataset: "archive", maxScanGigabytes: 150},
		{name: "archive with periods", dataset: "archive", periodsGiven: true, maxScanGigabytes: 150},
		{name: "commits with periods", dataset: "commits", periodsGiven: true, maxScanGigabytes: 150, expectedError: true},
		{name: "the smallest limit", dataset: "commits", maxScanGigabytes: 1},
		{name: "the largest limit", dataset: "commits", maxScanGigabytes: 1_000_000},
		{name: "no limit", dataset: "commits", expectedError: true},
		{name: "a negative limit", dataset: "commits", maxScanGigabytes: -5, expectedError: true},
		{name: "a limit beyond the largest", dataset: "commits", maxScanGigabytes: 1_000_001, expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := checkDomainOptions(testCase.dataset, testCase.periodsGiven, testCase.maxScanGigabytes)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("checkDomainOptions() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if err != nil && !errors.Is(err, altshiftErrors.ErrValidationError) {
				t.Errorf("error = %v, expected a validation error", err)
			}
		})
	}
}

func TestConfirmed(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		answers  io.Reader
		expected bool
		// expectedLineEnd is whether the question's line is ended for want of an answer that ended it.
		expectedLineEnd bool
	}{
		{name: "y", answers: strings.NewReader("y\n"), expected: true},
		{name: "yes with no line end", answers: strings.NewReader("Yes"), expected: true, expectedLineEnd: true},
		{name: "n", answers: strings.NewReader("n\n")},
		{name: "only the first line counts", answers: strings.NewReader("\ny\n")},
		{name: "nothing", answers: strings.NewReader(""), expectedLineEnd: true},
		{name: "nowhere to read from", expectedLineEnd: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var question bytes.Buffer
			if got := confirmed(&question, testCase.answers, "Run the search?"); got != testCase.expected {
				t.Errorf("confirmed() = %t, expected %t", got, testCase.expected)
			}
			expectedQuestion := "Run the search? [y/N] "
			if testCase.expectedLineEnd {
				expectedQuestion += "\n"
			}
			if question.String() != expectedQuestion {
				t.Errorf("question = %q, expected %q", question.String(), expectedQuestion)
			}
		})
	}
}

func TestEnvironmentTokenSource(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		environment map[string]string
		expected    string
	}{
		{name: "none"},
		{name: "empty", environment: map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": ""}},
		{name: "google", environment: map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "first"}, expected: "first"},
		{name: "gcloud", environment: map[string]string{"CLOUDSDK_AUTH_ACCESS_TOKEN": "second"}, expected: "second"},
		{
			name:        "both",
			environment: map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "first", "CLOUDSDK_AUTH_ACCESS_TOKEN": "second"},
			expected:    "first",
		},
		{name: "another variable", environment: map[string]string{"ACCESS_TOKEN": "third"}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			source := environmentTokenSource(func(variable string) string { return testCase.environment[variable] })
			if source == nil {
				if testCase.expected != "" {
					t.Error("no token source")
				}
				return
			}

			token, err := source.Token()
			if err != nil {
				t.Fatalf("Token() error = %v", err)
			}
			if token.AccessToken != testCase.expected {
				t.Errorf("access token = %q, expected %q", token.AccessToken, testCase.expected)
			}
		})
	}
}
