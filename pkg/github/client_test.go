package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Motmedel/github_osint/pkg/github/github_config"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
)

// TestRequestsLeaveTheConfigAlone checks that a request's options are not appended into the array of
// the client's configured ones, which concurrent requests share: one would go out with another's.
func TestRequestsLeaveTheConfigAlone(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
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
