package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	argument_parser "github.com/altshiftab/utils_go/pkg/cli/argument_parser"
	argumentParserErrors "github.com/altshiftab/utils_go/pkg/cli/argument_parser/errors"
	"github.com/altshiftab/utils_go/pkg/cli/argument_parser/option"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	altshiftHttpErrors "github.com/altshiftab/utils_go/pkg/http/errors"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
	altshiftLog "github.com/altshiftab/utils_go/pkg/log"
	altshiftErrorLogger "github.com/altshiftab/utils_go/pkg/log/error_logger"

	"github.com/Motmedel/github_osint/pkg/github"
	"github.com/Motmedel/github_osint/pkg/github/github_config"
	"github.com/Motmedel/github_osint/pkg/github/types/commit"
	"github.com/Motmedel/github_osint/pkg/github/types/repository"
)

// defaultMaxCommits keeps a search for an address with millions of commits from running for hours.
const defaultMaxCommits = 10000

type CommitAuthor struct {
	Name         string
	EmailAddress string
}

func (a CommitAuthor) String() string {
	return a.EmailAddress + " " + a.Name
}

type RepositoryInfo struct {
	Name          string
	Owner         string
	CommitAuthors map[CommitAuthor]struct{}
}

// String returns the repository's name, underlined, and its commit authors, sorted, a line each.
func (info *RepositoryInfo) String() string {
	authorStrings := make([]string, 0, len(info.CommitAuthors))
	for author := range info.CommitAuthors {
		authorStrings = append(authorStrings, author.String())
	}
	slices.Sort(authorStrings)

	return strings.Join(slices.Concat([]string{info.Name, strings.Repeat("-", len(info.Name))}, authorStrings), "\n")
}

// authorPrinter writes commit authors as they are met, across repositories scanned side by side: each on a line the
// first time it is met or, per repository, each repository with its authors once it has been scanned.
type authorPrinter struct {
	writer io.Writer

	mutex   sync.Mutex
	seen    map[CommitAuthor]struct{}
	printed bool
}

// printAuthors writes a line for each author of the commits that no earlier commit had.
func (printer *authorPrinter) printAuthors(commits []*commit.Commit) {
	printer.mutex.Lock()
	defer printer.mutex.Unlock()

	if printer.seen == nil {
		printer.seen = make(map[CommitAuthor]struct{})
	}
	for _, c := range commits {
		author := extractAuthor(c)
		if author == nil {
			continue
		}
		if _, ok := printer.seen[*author]; ok {
			continue
		}
		printer.seen[*author] = struct{}{}

		// A line that cannot be written, to a closed pipe say, is not worth ending the scan over.
		_, _ = fmt.Fprintln(printer.writer, author.String())
	}
}

// printRepository writes a repository with its authors, a blank line apart from the one before it.
func (printer *authorPrinter) printRepository(info *RepositoryInfo) {
	if info == nil {
		return
	}

	printer.mutex.Lock()
	defer printer.mutex.Unlock()

	if printer.printed {
		_, _ = fmt.Fprintln(printer.writer)
	}
	printer.printed = true

	_, _ = fmt.Fprintln(printer.writer, info.String())
}

// processRepository collects the commit authors of a repository's branches, handing the commits to onCommits, where
// that is given, a page at a time as they are fetched.
func processRepository(
	ctx context.Context,
	client *github.Client,
	repo *repository.Repository,
	onCommits func(commits []*commit.Commit),
) (*RepositoryInfo, error) {
	branches, err := client.ListBranches(ctx, repo.FullName)
	if err != nil {
		return nil, fmt.Errorf("list branches: %w", err)
	}

	// If the repository is forked, only collect commits made after the fork date.
	var since string
	if repo.Fork {
		since = repo.CreatedAt
	}

	authors := make(map[CommitAuthor]struct{})

	for _, b := range branches {
		commits, err := client.ListCommitsFunc(ctx, repo.FullName, b.Name, since, onCommits)
		if err != nil {
			return nil, fmt.Errorf("list commits (branch %s): %w", b.Name, err)
		}

		for _, c := range commits {
			author := extractAuthor(c)
			if author != nil {
				authors[*author] = struct{}{}
			}
		}
	}

	owner := ""
	if repo.Owner != nil {
		owner = repo.Owner.Login
	}

	return &RepositoryInfo{
		Name:          repo.Name,
		Owner:         owner,
		CommitAuthors: authors,
	}, nil
}

func extractAuthor(c *commit.Commit) *CommitAuthor {
	if c == nil || c.Commit == nil || c.Commit.Author == nil {
		return nil
	}

	return &CommitAuthor{
		Name:         c.Commit.Author.Name,
		EmailAddress: c.Commit.Author.Email,
	}
}

// isBlockedRepository reports whether err stems from GitHub refusing to serve a repository at all, which it answers
// with 451 and does e.g. after a DMCA takedown. Such a repository is still listed among the owner's repositories, so
// nothing can be collected from it and it is not an error on part of the caller.
func isBlockedRepository(err error) bool {
	statusCodeError, ok := errors.AsType[*altshiftHttpErrors.Non2xxStatusCodeError](err)

	return ok && statusCodeError.StatusCode == http.StatusUnavailableForLegalReasons
}

// emailSearch is a commit search for an email address, and the date its matches are told apart by.
type emailSearch struct {
	query     string
	qualifier github.DateQualifier
}

// emailSearches returns the commit searches for the commits an email address authored and for those it committed,
// which differ where one applied, rebased or merged the work of another. The address is refused unless it is a bare
// one, since anything else in it, a space above all, would be read as more of the query.
func emailSearches(emailAddress string) ([]*emailSearch, error) {
	address, err := mail.ParseAddress(emailAddress)
	if err != nil {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: mail parse address: %w", altshiftErrors.ErrValidationError, err),
			emailAddress,
		)
	}
	if address.Address != emailAddress || strings.ContainsAny(emailAddress, " \t\r\n") {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: not a bare email address", altshiftErrors.ErrValidationError),
			emailAddress,
		)
	}

	return []*emailSearch{
		{query: "author-email:" + emailAddress, qualifier: github.AuthorDate},
		{query: "committer-email:" + emailAddress, qualifier: github.CommitterDate},
	}, nil
}

// repositoryNames returns the full names of the repositories the commits are in, sorted, each once.
func repositoryNames(items []*commit.SearchItem) []string {
	var names []string
	for _, item := range items {
		if item == nil || item.Repository == nil || item.Repository.FullName == "" {
			continue
		}
		names = append(names, item.Repository.FullName)
	}
	slices.Sort(names)

	return slices.Compact(names)
}

// ownerLines returns the owners of the repositories the commits are in, sorted, each once, as its login and whether
// it is a user or an organization.
func ownerLines(items []*commit.SearchItem) []string {
	var lines []string
	for _, item := range items {
		if item == nil || item.Repository == nil || item.Repository.Owner == nil || item.Repository.Owner.Login == "" {
			continue
		}
		owner := item.Repository.Owner
		lines = append(lines, owner.Login+"\t"+owner.Type)
	}
	slices.Sort(lines)

	return slices.Compact(lines)
}

// linePrinter writes where commits are, the repositories or their owners, each on a line the first time it is met.
type linePrinter struct {
	writer io.Writer
	owners bool
	seen   map[string]struct{}
}

// print writes a line for what the commits are in and no earlier commit was.
func (printer *linePrinter) print(items []*commit.SearchItem) {
	lines := repositoryNames(items)
	if printer.owners {
		lines = ownerLines(items)
	}

	if printer.seen == nil {
		printer.seen = make(map[string]struct{})
	}
	for _, line := range lines {
		if _, ok := printer.seen[line]; ok {
			continue
		}
		printer.seen[line] = struct{}{}

		// A line that cannot be written, to a closed pipe say, is not worth ending the search over.
		_, _ = fmt.Fprintln(printer.writer, line)
	}
}

// searchEmailAddressCommits hands the commits an email address authored or committed to onItems, a page at a time as
// GitHub's commit search serves them, at most maxCommits of each where that is positive. A commit the address both
// authored and committed is handed over twice.
func searchEmailAddressCommits(
	ctx context.Context,
	client *github.Client,
	emailAddress string,
	maxCommits int,
	onItems func(items []*commit.SearchItem),
) error {
	searches, err := emailSearches(emailAddress)
	if err != nil {
		return err
	}

	// One search after the other: GitHub refuses requests made side by side under its secondary rate limits.
	for _, search := range searches {
		result, err := client.SearchAllCommitsFunc(ctx, search.query, search.qualifier, maxCommits, onItems)
		if err != nil {
			return altshiftErrors.New(fmt.Errorf("search all commits func: %w", err), search.query)
		}

		switch {
		case result.Limited:
			slog.Warn(fmt.Sprintf(
				"Stopped at %d of the %d commits matching %s. The output is incomplete; --max-commits raises the limit.",
				len(result.Items), result.TotalCount, search.query,
			))
		case result.TotalCount > len(result.Items):
			slog.Warn(fmt.Sprintf(
				"GitHub served %d of the %d commits matching %s. The output is incomplete.",
				len(result.Items), result.TotalCount, search.query,
			))
		}
		if result.Skipped {
			slog.Warn(fmt.Sprintf(
				"More commits matching %s share one second than GitHub serves of a search. Some were passed over.",
				search.query,
			))
		}
		if result.Incomplete {
			slog.Warn(fmt.Sprintf("GitHub's search for %s timed out. The output may be incomplete.", search.query))
		}
	}

	return nil
}

// searchEmailAddress prints where the commits an email address authored or committed are, the repositories or their
// owners, each as soon as a commit in it is found.
func searchEmailAddress(
	ctx context.Context,
	client *github.Client,
	emailAddress string,
	owners bool,
	maxCommits int,
) error {
	printer := &linePrinter{writer: os.Stdout, owners: owners}

	return searchEmailAddressCommits(ctx, client, emailAddress, maxCommits, printer.print)
}

func main() {
	logger := &altshiftErrorLogger.Logger{
		Logger: slog.New(
			&altshiftLog.ContextHandler{
				Next: slog.NewJSONHandler(
					os.Stderr,
					&slog.HandlerOptions{AddSource: false, Level: slog.LevelInfo},
				),
				Extractors: []altshiftLog.ContextExtractor{
					&altshiftLog.ErrorContextExtractor{
						ContextExtractors: []altshiftLog.ContextExtractor{
							&altshiftLog.ErrorContextExtractor{},
						},
					},
				},
			},
		),
	}
	slog.SetDefault(logger.Logger)

	var accessToken string
	var repoUser string
	var perRepo bool
	var emailAddress string
	var owners bool
	var maxCommits int

	userGroup := &argument_parser.Group{
		Title: "Scanning a user's repositories",
		Options: []option.Option{
			option.NewStringOption('r', "repo-user", "The username of the GitHub user whose repositories to scan. Each commit author is listed as soon as it is found.", false, &repoUser),
			option.NewBoolOption('p', "per-repo", "Show commit authors per repository, each repository once it has been scanned.", false, &perRepo),
		},
	}
	emailAddressGroup := &argument_parser.Group{
		Title: "Searching for an email address's commits",
		Options: []option.Option{
			option.NewStringOption('e', "email-address", "The email address whose commits, authored or committed, to search for. The repositories they are in are listed, each as soon as it is found.", false, &emailAddress),
			option.NewBoolOption('o', "owners", "List the owners of the repositories, users and organizations, rather than the repositories.", false, &owners),
			option.WithDefault(
				option.NewIntOption('m', "max-commits", "The most commits to fetch of those authored, and of those committed. 0 fetches them all, which takes about a minute per 3000.", false, &maxCommits),
				strconv.Itoa(defaultMaxCommits),
			),
		},
	}

	parser := &argument_parser.Parser{
		Description: "List the authors that appear in the commit history of a user's repositories, " +
			"or where on GitHub the commits authored or committed with an email address are.\n\n" +
			"The information is obtained by making requests with the GitHub REST API. " +
			"One must authenticate using a personal access token to avoid traffic limitations.\n" +
			"A user's repositories are scanned in all branches. " +
			"In case the repository is forked, only commits made after the fork date are examined.\n" +
			"An email address is looked up with GitHub's commit search, which covers default branches only " +
			"and leaves out most forks.",
		Options: slices.Concat(
			[]option.Option{
				option.NewStringOption('t', "access-token", "A GitHub personal access token.", true, &accessToken),
			},
			userGroup.Options,
			emailAddressGroup.Options,
		),
		Groups: []*argument_parser.Group{userGroup, emailAddressGroup},
		ExclusiveGroups: []*argument_parser.ExclusiveGroup{
			{Groups: []*argument_parser.Group{userGroup, emailAddressGroup}, Required: true},
		},
	}

	if err := parser.Validate(); err != nil {
		logger.FatalWithExitingMessage(
			"The argument parser is declared wrongly.",
			altshiftErrors.New(fmt.Errorf("validate: %w", err)),
		)
	}

	if err := parser.Parse(); err != nil {
		if errors.Is(err, argumentParserErrors.ErrHelp) {
			os.Exit(0)
		}
		logger.FatalWithExitingMessage(
			"An error occurred when parsing arguments.",
			altshiftErrors.New(fmt.Errorf("parse: %w", err)),
		)
	}

	if accessToken == "" || (repoUser == "" && emailAddress == "") {
		fmt.Fprint(os.Stderr, parser.FormatHelp())
		os.Exit(1)
	}

	client := github.NewClient(
		github_config.WithFetchOptions(
			fetch_config.WithHeaders(map[string]string{
				"Authorization": "Bearer " + accessToken,
				"Accept":        "application/vnd.github.v3+json",
			}),
			fetch_config.WithRetryConfig(github.NewRetryConfig()),
		),
	)

	ctx := context.Background()

	if emailAddress != "" {
		if err := searchEmailAddress(ctx, client, emailAddress, owners, maxCommits); err != nil {
			logger.FatalWithExitingMessage(
				"An error occurred when searching for the email address's commits.",
				altshiftErrors.New(fmt.Errorf("search email address: %w", err), emailAddress),
			)
		}

		return
	}

	repositories, err := client.ListRepositories(ctx, repoUser)
	if err != nil {
		logger.FatalWithExitingMessage(
			"An error occurred when listing repositories.",
			altshiftErrors.New(fmt.Errorf("list repositories: %w", err), repoUser),
		)
	}

	printer := &authorPrinter{writer: os.Stdout}
	var onCommits func(commits []*commit.Commit)
	if !perRepo {
		onCommits = printer.printAuthors
	}

	var wg sync.WaitGroup
	for _, repo := range repositories {
		wg.Go(func() {
			repoInfo, err := processRepository(ctx, client, repo, onCommits)
			if err != nil {
				if isBlockedRepository(err) {
					slog.Warn("Access to the repository is blocked. Skipping.", "repository", repo.FullName)
					return
				}

				logger.ErrorWithSkippingMessage(
					fmt.Sprintf("An error occurred when processing repository %s.", repo.FullName),
					altshiftErrors.New(fmt.Errorf("process repository: %w", err), repo.FullName),
				)
				return
			}

			if perRepo {
				printer.printRepository(repoInfo)
			}
		})
	}

	wg.Wait()
}
