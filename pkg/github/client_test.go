package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Motmedel/github_osint/pkg/github/github_config"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
)

// TestRequestsLeaveTheConfigAlone checks that a request's options are not appended into the array of
// the client's configured ones, which concurrent requests share: one would go out with another's.
func TestRequestsLeaveTheConfigAlone(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/search/commits" {
			_, _ = writer.Write([]byte(`{"total_count": 0, "items": []}`))
			return
		}
		_, _ = writer.Write([]byte("[]"))
	}))
	t.Cleanup(server.Close)

	baseUrl, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse the server's url: %v", err)
	}

	testCases := []struct {
		name string
		call func(ctx context.Context, client *Client, option fetch_config.Option) error
	}{
		{
			name: "list repositories",
			call: func(ctx context.Context, client *Client, option fetch_config.Option) error {
				_, err := client.ListRepositories(ctx, "user", option)
				return err
			},
		},
		{
			name: "list branches",
			call: func(ctx context.Context, client *Client, option fetch_config.Option) error {
				_, err := client.ListBranches(ctx, "owner/repository", option)
				return err
			},
		},
		{
			name: "list commits",
			call: func(ctx context.Context, client *Client, option fetch_config.Option) error {
				_, err := client.ListCommits(ctx, "owner/repository", "main", "", option)
				return err
			},
		},
		{
			name: "search commits",
			call: func(ctx context.Context, client *Client, option fetch_config.Option) error {
				_, err := client.SearchCommits(ctx, "author-email:user@example.com", option)
				return err
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Three appends of one option each leave room for a fourth.
			header := fetch_config.WithHeaders(map[string]string{"Accept": "application/json"})
			client := NewClientWithBaseUrl(
				baseUrl,
				github_config.WithFetchOptions(header),
				github_config.WithFetchOptions(header),
				github_config.WithFetchOptions(header),
			)
			configured := client.config.FetchOptions
			if cap(configured) == len(configured) {
				t.Fatalf("the configured options have no capacity to spare, which the test needs")
			}

			if err := testCase.call(t.Context(), client, fetch_config.WithHeaders(map[string]string{"X-Request": "1"})); err != nil {
				t.Fatalf("call: %v", err)
			}

			for index, option := range configured[len(configured):cap(configured)] {
				if option != nil {
					t.Errorf("the request's option was written into the configured options' array, at %d", len(configured)+index)
				}
			}
		})
	}
}

// searchServer serves a commit search with matching commits, of which it hands out no more than served, one page at
// a time, and records the queries and the pages asked for. A page past the served ones is answered with 422, as
// GitHub answers it.
type searchServer struct {
	matching int
	served   int
	null     bool

	mu      sync.Mutex
	queries []string
	pages   []int
}

func (server *searchServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	pageNumber, _ := strconv.Atoi(query.Get("page"))
	perPage, _ := strconv.Atoi(query.Get(perPageParameter))

	server.mu.Lock()
	server.queries = append(server.queries, query.Get("q"))
	server.pages = append(server.pages, pageNumber)
	server.mu.Unlock()

	writer.Header().Set("Content-Type", "application/json")

	if server.null {
		_, _ = writer.Write([]byte("null"))
		return
	}

	start := (pageNumber - 1) * perPage
	if pageNumber < 1 || perPage < 1 || (start >= server.served && start != 0) {
		writer.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = writer.Write([]byte(`{"message": "Only the first 1000 search results are available"}`))
		return
	}

	items := make([]map[string]any, 0, perPage)
	for index := start; index < min(start+perPage, server.served); index++ {
		items = append(items, map[string]any{
			"sha":    fmt.Sprintf("%040d", index),
			"commit": map[string]any{"author": map[string]any{"name": "User", "email": "user@example.com"}},
			"author": map[string]any{"login": "user"},
			"repository": map[string]any{
				"name":      "repository",
				"full_name": "organization/repository",
				"owner":     map[string]any{"login": "organization", "type": "Organization"},
			},
		})
	}

	_ = json.NewEncoder(writer).Encode(map[string]any{"total_count": server.matching, "items": items})
}

func TestSearchCommits(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		matching      int
		served        int
		null          bool
		expectedPages []int
		expectedItems int
		expectedError bool
	}{
		{name: "no matches", expectedPages: []int{1}},
		{name: "one short page", matching: 3, served: 3, expectedPages: []int{1}, expectedItems: 3},
		{name: "one full page", matching: 100, served: 100, expectedPages: []int{1}, expectedItems: 100},
		{name: "several pages", matching: 250, served: 250, expectedPages: []int{1, 2, 3}, expectedItems: 250},
		{
			name:          "more matches than are served",
			matching:      5000,
			served:        MaxNumSearchResults,
			expectedPages: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			expectedItems: MaxNumSearchResults,
		},
		{name: "null body", null: true, expectedPages: []int{1}, expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			handler := &searchServer{matching: testCase.matching, served: testCase.served, null: testCase.null}
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)

			baseUrl, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse the server's url: %v", err)
			}

			const query = "author-email:user@example.com"
			result, err := NewClientWithBaseUrl(baseUrl, github_config.WithSearchInterval(0)).SearchCommits(t.Context(), query)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("SearchCommits() error = %v, expected an error: %v", err, testCase.expectedError)
			}

			if fmt.Sprint(handler.pages) != fmt.Sprint(testCase.expectedPages) {
				t.Errorf("pages asked for = %v, expected %v", handler.pages, testCase.expectedPages)
			}
			for _, got := range handler.queries {
				if got != query {
					t.Errorf("query sent = %q, expected %q", got, query)
				}
			}

			if testCase.expectedError {
				return
			}

			if len(result.Items) != testCase.expectedItems {
				t.Errorf("len(Items) = %d, expected %d", len(result.Items), testCase.expectedItems)
			}
			if result.TotalCount != testCase.matching {
				t.Errorf("TotalCount = %d, expected %d", result.TotalCount, testCase.matching)
			}
			for _, item := range result.Items {
				if item.Author == nil || item.Author.Login != "user" {
					t.Fatalf("an item's author = %+v, expected the login user", item.Author)
				}
				if item.Repository == nil || item.Repository.FullName != "organization/repository" ||
					item.Repository.Owner == nil || item.Repository.Owner.Type != "Organization" {
					t.Fatalf("an item's repository = %+v, expected organization/repository of an organization", item.Repository)
				}
			}
		})
	}
}

func TestSearchCommitsEmptyQuery(t *testing.T) {
	t.Parallel()

	if _, err := NewClient().SearchCommits(t.Context(), ""); err == nil {
		t.Error("SearchCommits() with an empty query returned no error")
	}
}

// TestSearchCommitsAreSpaced checks, in a bubble's fake time, that search requests start no closer than the interval,
// across calls as well as across the pages of one, and that a cancelled context ends the wait.
func TestSearchCommitsAreSpaced(t *testing.T) {
	t.Parallel()

	const interval = 2 * time.Second

	testCases := []struct {
		name string
		// calls is how many pages each search in turn has.
		calls []int
	}{
		{name: "one page", calls: []int{1}},
		{name: "three pages", calls: []int{3}},
		{name: "two searches", calls: []int{2, 1}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				client := NewClient(github_config.WithSearchInterval(interval))

				var starts []time.Time
				for _, pages := range testCase.calls {
					for range pages {
						if err := client.waitForSearch(t.Context()); err != nil {
							t.Fatalf("waitForSearch(): %v", err)
						}
						starts = append(starts, time.Now())
					}
				}

				for index := 1; index < len(starts); index++ {
					if got := starts[index].Sub(starts[index-1]); got != interval {
						t.Errorf("request %d started %v after the one before it, expected %v", index, got, interval)
					}
				}

				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if err := client.waitForSearch(ctx); err == nil {
					t.Error("waitForSearch() with a cancelled context returned no error")
				}
			})
		})
	}
}
