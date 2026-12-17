package github_config

import (
	"maps"
	"testing"
	"time"

	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
)

func header(name string, value string) fetch_config.Option {
	return fetch_config.WithHeaders(map[string]string{name: value})
}

func TestNew(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		options         []Option
		expectedCount   int
		expectedHeaders map[string]string
	}{
		{name: "no options"},
		{name: "an option without fetch options", options: []Option{WithFetchOptions()}},
		{
			name:            "one option with several fetch options",
			options:         []Option{WithFetchOptions(header("Accept", "application/json"), header("X-First", "1"))},
			expectedCount:   2,
			expectedHeaders: map[string]string{"Accept": "application/json", "X-First": "1"},
		},
		{
			name: "several options are kept in order",
			options: []Option{
				WithFetchOptions(header("Accept", "application/json")),
				WithFetchOptions(header("Accept", "text/plain"), header("X-Second", "2")),
			},
			expectedCount:   3,
			expectedHeaders: map[string]string{"Accept": "text/plain", "X-Second": "2"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			config := New(testCase.options...)
			if config == nil {
				t.Fatal("New() = nil")
			}
			if len(config.FetchOptions) != testCase.expectedCount {
				t.Fatalf("len(FetchOptions) = %d, expected %d", len(config.FetchOptions), testCase.expectedCount)
			}

			// What the options amount to is read off the fetch configuration they build.
			got := fetch_config.New(config.FetchOptions...).Headers
			if !maps.Equal(got, testCase.expectedHeaders) {
				t.Errorf("headers = %v, expected %v", got, testCase.expectedHeaders)
			}
		})
	}
}

func TestSearchInterval(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		options  []Option
		expected time.Duration
	}{
		{name: "default", expected: DefaultSearchInterval},
		{name: "set", options: []Option{WithSearchInterval(time.Minute)}, expected: time.Minute},
		{name: "none", options: []Option{WithSearchInterval(0)}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := New(testCase.options...).SearchInterval; got != testCase.expected {
				t.Errorf("SearchInterval = %v, expected %v", got, testCase.expected)
			}
		})
	}
}
