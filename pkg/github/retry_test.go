package github

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config/retry_config"

	"github.com/Motmedel/github_osint/pkg/github/github_config"
)

const secondaryRateLimitBody = `{"message": "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`

func TestRateLimitDelay(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)

	testCases := []struct {
		name          string
		response      *http.Response
		body          string
		expectedRetry bool
		expectedDelay *time.Duration
	}{
		{name: "no response"},
		{name: "ok", response: &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}},
		{
			name:     "forbidden for want of permission",
			response: &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"X-Ratelimit-Remaining": {"4999"}}},
			body:     `{"message": "Resource not accessible by personal access token"}`,
		},
		{
			name:     "blocked repository",
			response: &http.Response{StatusCode: http.StatusUnavailableForLegalReasons, Header: http.Header{}},
		},
		{
			name:          "secondary rate limit",
			response:      &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"X-Ratelimit-Remaining": {"22"}}},
			body:          secondaryRateLimitBody,
			expectedRetry: true,
			expectedDelay: new(SecondaryRateLimitDelay),
		},
		{
			name:          "secondary rate limit that says when to come back",
			response:      &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Retry-After": {"30"}}},
			body:          secondaryRateLimitBody,
			expectedRetry: true,
		},
		{
			name: "primary rate limit",
			response: &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {"1800000020"}},
			},
			expectedRetry: true,
			expectedDelay: new(21 * time.Second),
		},
		{
			name: "primary rate limit already reset",
			response: &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {"1799999990"}},
			},
			expectedRetry: true,
			expectedDelay: new(time.Second),
		},
		{
			name: "primary rate limit without a reset time",
			response: &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"X-Ratelimit-Remaining": {"0"}},
			},
			expectedRetry: true,
			expectedDelay: new(SecondaryRateLimitDelay),
		},
		{
			name:          "too many requests",
			response:      &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}},
			expectedRetry: true,
			expectedDelay: new(SecondaryRateLimitDelay),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := isRateLimited(testCase.response, []byte(testCase.body)); got != testCase.expectedRetry {
				t.Errorf("isRateLimited() = %v, expected %v", got, testCase.expectedRetry)
			}

			got := rateLimitDelay(testCase.response, []byte(testCase.body), now)
			switch {
			case got == nil && testCase.expectedDelay == nil:
			case got == nil || testCase.expectedDelay == nil:
				t.Errorf("rateLimitDelay() = %v, expected %v", got, testCase.expectedDelay)
			case *got != *testCase.expectedDelay:
				t.Errorf("rateLimitDelay() = %v, expected %v", *got, *testCase.expectedDelay)
			}
		})
	}
}

// TestRetryConfigWaitsOutRateLimit checks, through a real request, that a refusal for rate is made again and that one
// for want of permission is not.
func TestRetryConfigWaitsOutRateLimit(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		refusal          string
		retryAfter       string
		expectedRequests int32
		expectedError    bool
	}{
		{name: "rate limited once", refusal: secondaryRateLimitBody, retryAfter: "0", expectedRequests: 2},
		{
			name:             "no permission",
			refusal:          `{"message": "Resource not accessible by personal access token"}`,
			expectedRequests: 1,
			expectedError:    true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				if requests.Add(1) == 1 {
					if testCase.retryAfter != "" {
						writer.Header().Set("Retry-After", testCase.retryAfter)
					}
					writer.WriteHeader(http.StatusForbidden)
					_, _ = writer.Write([]byte(testCase.refusal))
					return
				}
				_, _ = writer.Write([]byte(`{"total_count": 0, "items": []}`))
			}))
			t.Cleanup(server.Close)

			baseUrl, err := url.Parse(server.URL)
			if err != nil {
				t.Fatalf("parse the server's url: %v", err)
			}

			client := NewClientWithBaseUrl(
				baseUrl,
				github_config.WithSearchInterval(0),
				github_config.WithFetchOptions(
					fetch_config.WithRetryConfig(NewRetryConfig(retry_config.WithBaseDelay(time.Millisecond))),
				),
			)

			_, err = client.SearchCommits(t.Context(), "author-email:user@example.com")
			if (err != nil) != testCase.expectedError {
				t.Errorf("SearchCommits() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if got := requests.Load(); got != testCase.expectedRequests {
				t.Errorf("requests made = %d, expected %d", got, testCase.expectedRequests)
			}
		})
	}
}
