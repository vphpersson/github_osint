package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Motmedel/github_osint/pkg/github/github_config"
	"github.com/Motmedel/github_osint/pkg/github/types/commit"
)

var searchEpoch = time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)

// datedSearchServer serves a commit search over commits made the given numbers of seconds after searchEpoch, as GitHub
// does: oldest first when asked to sort, narrowed by a ">=" date qualifier in the query, and never more than
// MaxNumSearchResults of what matches.
type datedSearchServer struct {
	seconds []int
	// ignoreDate serves every search as though it had no date qualifier.
	ignoreDate bool
}

func (server *datedSearchServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	values := request.URL.Query()
	pageNumber, _ := strconv.Atoi(values.Get("page"))
	perPage, _ := strconv.Atoi(values.Get(perPageParameter))
	qualifier := values.Get("sort")

	writer.Header().Set("Content-Type", "application/json")

	if qualifier == "" || values.Get("order") != "asc" {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}

	var from time.Time
	for word := range strings.FieldsSeq(values.Get("q")) {
		if value, ok := strings.CutPrefix(word, qualifier+":>="); ok && !server.ignoreDate {
			parsed, err := time.Parse(time.RFC3339, value)
			if err != nil {
				writer.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			from = parsed
		}
	}

	var matching []int
	for index, second := range server.seconds {
		if !searchEpoch.Add(time.Duration(second) * time.Second).Before(from) {
			matching = append(matching, index)
		}
	}
	slices.SortStableFunc(matching, func(a int, b int) int { return server.seconds[a] - server.seconds[b] })

	start := (pageNumber - 1) * perPage
	if start >= MaxNumSearchResults {
		writer.WriteHeader(http.StatusUnprocessableEntity)
		return
	}

	items := make([]map[string]any, 0, perPage)
	for _, index := range matching[min(start, len(matching)):min(start+perPage, len(matching), MaxNumSearchResults)] {
		// A date as GitHub gives it, in the zone the commit was made in.
		date := searchEpoch.Add(time.Duration(server.seconds[index]) * time.Second).
			In(time.FixedZone("", -7*60*60)).Format("2006-01-02T15:04:05.000-07:00")

		who := "author"
		if qualifier == string(CommitterDate) {
			who = "committer"
		}

		items = append(items, map[string]any{
			"sha":        fmt.Sprintf("%040d", index),
			"commit":     map[string]any{who: map[string]any{"date": date}},
			"repository": map[string]any{"full_name": "user/repository"},
		})
	}

	_ = json.NewEncoder(writer).Encode(map[string]any{"total_count": len(matching), "items": items})
}

func TestSearchAllCommits(t *testing.T) {
	t.Parallel()

	spread := func(count int, perSecond int) []int {
		seconds := make([]int, count)
		for index := range seconds {
			seconds[index] = index / perSecond
		}
		// Not in order, as nothing says the commits are stored so.
		slices.Reverse(seconds)

		return seconds
	}

	later := func(count int) []int {
		seconds := make([]int, count)
		for index := range seconds {
			seconds[index] = index + 1
		}

		return seconds
	}

	testCases := []struct {
		name            string
		seconds         []int
		qualifier       DateQualifier
		limit           int
		ignoreDate      bool
		expectedItems   int
		expectedLimited bool
		expectedSkipped bool
	}{
		{name: "no matches", qualifier: AuthorDate},
		{name: "fewer than one search serves", seconds: spread(300, 1), qualifier: AuthorDate, expectedItems: 300},
		{name: "exactly what one search serves", seconds: spread(1000, 1), qualifier: AuthorDate, expectedItems: 1000},
		{name: "more than one search serves", seconds: spread(2275, 1), qualifier: AuthorDate, expectedItems: 2275},
		{name: "by the committer's date", seconds: spread(2275, 1), qualifier: CommitterDate, expectedItems: 2275},
		{name: "several commits a second", seconds: spread(2275, 7), qualifier: AuthorDate, expectedItems: 2275},
		{
			name:            "limited",
			seconds:         spread(2275, 1),
			qualifier:       AuthorDate,
			limit:           1500,
			expectedItems:   1500,
			expectedLimited: true,
		},
		{name: "a limit above the matches", seconds: spread(2275, 1), qualifier: AuthorDate, limit: 5000, expectedItems: 2275},
		{
			name: "more in one second than a search serves",
			// 1500 in the first second, of which 1000 can be had, then 100 in the seconds after it.
			seconds:         slices.Concat(make([]int, 1500), later(100)),
			qualifier:       AuthorDate,
			expectedItems:   1100,
			expectedSkipped: true,
		},
		{
			name:            "a search that does not narrow by date ends",
			seconds:         spread(2275, 1),
			qualifier:       AuthorDate,
			ignoreDate:      true,
			expectedItems:   1000,
			expectedSkipped: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(&datedSearchServer{seconds: testCase.seconds, ignoreDate: testCase.ignoreDate})
			t.Cleanup(server.Close)

			baseUrl, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse the server's url: %v", err)
			}

			client := NewClientWithBaseUrl(baseUrl, github_config.WithSearchInterval(0))
			// What is handed over as it arrives has to be the result, and has to come before the search is over.
			var streamed []string
			var calls int
			result, err := client.SearchAllCommitsFunc(
				t.Context(),
				"author-email:user@example.com",
				testCase.qualifier,
				testCase.limit,
				func(items []*commit.SearchItem) {
					calls++
					if len(items) == 0 || len(items) > MaxNumResultsPerPage {
						t.Errorf("handed %d commits at once, expected 1 to %d", len(items), MaxNumResultsPerPage)
					}
					for _, item := range items {
						streamed = append(streamed, item.Sha)
					}
				},
			)
			if err != nil {
				t.Fatalf("SearchAllCommitsFunc(): %v", err)
			}

			var returned []string
			for _, item := range result.Items {
				returned = append(returned, item.Sha)
			}
			if !slices.Equal(streamed, returned) {
				t.Errorf("%d commits were handed over as they arrived, which are not the %d of the result", len(streamed), len(returned))
			}
			if expectedCalls := (testCase.expectedItems + MaxNumResultsPerPage - 1) / MaxNumResultsPerPage; calls < expectedCalls {
				t.Errorf("the commits were handed over in %d calls, expected at least %d", calls, expectedCalls)
			}

			plain, err := client.SearchAllCommits(t.Context(), "author-email:user@example.com", testCase.qualifier, testCase.limit)
			if err != nil {
				t.Fatalf("SearchAllCommits(): %v", err)
			}
			if len(plain.Items) != len(result.Items) {
				t.Errorf("SearchAllCommits() returned %d commits, expected %d", len(plain.Items), len(result.Items))
			}

			if len(result.Items) != testCase.expectedItems {
				t.Errorf("len(Items) = %d, expected %d", len(result.Items), testCase.expectedItems)
			}
			if result.TotalCount != len(testCase.seconds) {
				t.Errorf("TotalCount = %d, expected %d", result.TotalCount, len(testCase.seconds))
			}
			if result.Limited != testCase.expectedLimited {
				t.Errorf("Limited = %v, expected %v", result.Limited, testCase.expectedLimited)
			}
			if result.Skipped != testCase.expectedSkipped {
				t.Errorf("Skipped = %v, expected %v", result.Skipped, testCase.expectedSkipped)
			}

			seen := make(map[string]struct{})
			for _, item := range result.Items {
				if _, ok := seen[item.Sha]; ok {
					t.Fatalf("the commit %s is in the result twice", item.Sha)
				}
				seen[item.Sha] = struct{}{}
			}
		})
	}
}

func TestSearchAllCommitsRefusesEmpty(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		query     string
		qualifier DateQualifier
	}{
		{name: "empty query", qualifier: AuthorDate},
		{name: "empty qualifier", query: "author-email:user@example.com"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if _, err := NewClient().SearchAllCommits(t.Context(), testCase.query, testCase.qualifier, 0); err == nil {
				t.Error("SearchAllCommits() returned no error")
			}
		})
	}
}
