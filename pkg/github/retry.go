package github

import (
	"bytes"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config/retry_config"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config/retry_config/response_checker"
)

// RetryCount is how many times a request is made again. A refusal for rate is waited out for a minute or more each
// time, so the count is also how long a request may take.
const RetryCount = 5

// SecondaryRateLimitDelay is how long to wait after a refusal for rate that says nothing of when to come back, which
// is what GitHub asks for: at least a minute.
const SecondaryRateLimitDelay = time.Minute

// isRateLimited reports whether a response is GitHub refusing a request for being one too many. It answers that with
// 403 as well as 429, and a 403 is also what a lack of permission gets, so the status code alone does not say.
func isRateLimited(response *http.Response, responseBody []byte) bool {
	if response == nil {
		return false
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if response.StatusCode != http.StatusForbidden {
		return false
	}

	return response.Header.Get("Retry-After") != "" ||
		response.Header.Get("X-RateLimit-Remaining") == "0" ||
		bytes.Contains(bytes.ToLower(responseBody), []byte("rate limit"))
}

// rateLimitDelay returns how long to wait before making a rate-limited request again, or nil where the response is
// not such a refusal or carries a Retry-After header, which says it already.
func rateLimitDelay(response *http.Response, responseBody []byte, now time.Time) *time.Duration {
	if !isRateLimited(response, responseBody) || response.Header.Get("Retry-After") != "" {
		return nil
	}

	// The primary limit: nothing is left until the window is reset.
	if response.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(response.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return new(max(time.Unix(reset, 0).Sub(now), 0) + time.Second)
		}
	}

	return new(SecondaryRateLimitDelay)
}

// NewRetryConfig returns a retry configuration that also waits out GitHub's refusals for rate, the primary limit's
// and the secondary ones', which the default configuration takes for refusals that stand.
func NewRetryConfig(options ...retry_config.Option) *retry_config.Config {
	return retry_config.New(
		append(
			[]retry_config.Option{
				retry_config.WithCount(RetryCount),
				retry_config.WithResponseChecker(response_checker.New(
					func(response *http.Response, responseBody []byte, err error) bool {
						if isRateLimited(response, responseBody) {
							slog.Warn("GitHub refused a request for rate. Waiting before making it again.")
							return true
						}

						return retry_config.DefaultResponseChecker.Check(response, responseBody, err)
					},
				)),
				retry_config.WithRetryAfterFunc(func(response *http.Response, responseBody []byte) *time.Duration {
					return rateLimitDelay(response, responseBody, time.Now())
				}),
			},
			options...,
		)...,
	)
}
