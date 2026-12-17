package github_config

import (
	"time"

	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
)

// DefaultSearchInterval spaces search requests to the 30 a minute GitHub allows an authenticated caller. Made in a
// burst, far fewer are refused under its secondary rate limits, each refusal costing a minute's wait.
const DefaultSearchInterval = 2 * time.Second

type Config struct {
	FetchOptions []fetch_config.Option
	// SearchInterval is the least time between the starts of two search requests.
	SearchInterval time.Duration
}

type Option func(*Config)

func New(options ...Option) *Config {
	config := &Config{SearchInterval: DefaultSearchInterval}
	for _, option := range options {
		option(config)
	}

	return config
}

func WithFetchOptions(fetchOptions ...fetch_config.Option) Option {
	return func(config *Config) {
		config.FetchOptions = append(config.FetchOptions, fetchOptions...)
	}
}

func WithSearchInterval(searchInterval time.Duration) Option {
	return func(config *Config) {
		config.SearchInterval = searchInterval
	}
}
