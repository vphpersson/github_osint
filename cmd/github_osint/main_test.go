package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	altshiftHttpErrors "github.com/altshiftab/utils_go/pkg/http/errors"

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
