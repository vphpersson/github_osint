package main

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	altshiftHttpErrors "github.com/altshiftab/utils_go/pkg/http/errors"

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

func TestAuthorEmailQuery(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		emailAddress  string
		expected      string
		expectedError bool
	}{
		{name: "bare address", emailAddress: "user@example.com", expected: "author-email:user@example.com"},
		{name: "plus tag", emailAddress: "user+tag@example.com", expected: "author-email:user+tag@example.com"},
		{
			name:         "noreply address",
			emailAddress: "1234+user@users.noreply.example.net",
			expected:     "author-email:1234+user@users.noreply.example.net",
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

			got, err := authorEmailQuery(testCase.emailAddress)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("authorEmailQuery() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if err != nil && !errors.Is(err, altshiftErrors.ErrValidationError) {
				t.Errorf("authorEmailQuery() error = %v, expected a validation error", err)
			}
			if got != testCase.expected {
				t.Errorf("authorEmailQuery() = %q, expected %q", got, testCase.expected)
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
