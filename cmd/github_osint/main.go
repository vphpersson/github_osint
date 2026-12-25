package main

import (
	"bufio"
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
	"time"
	"unicode"

	argument_parser "github.com/altshiftab/utils_go/pkg/cli/argument_parser"
	argumentParserErrors "github.com/altshiftab/utils_go/pkg/cli/argument_parser/errors"
	"github.com/altshiftab/utils_go/pkg/cli/argument_parser/option"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery/bigquery_config"
	altshiftContext "github.com/altshiftab/utils_go/pkg/context"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	altshiftHttpErrors "github.com/altshiftab/utils_go/pkg/http/errors"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
	altshiftLog "github.com/altshiftab/utils_go/pkg/log"
	altshiftErrorLogger "github.com/altshiftab/utils_go/pkg/log/error_logger"
	oauth2Token "github.com/altshiftab/utils_go/pkg/oauth2/types/token"
	"github.com/altshiftab/utils_go/pkg/oauth2/types/token_source"
	"github.com/altshiftab/utils_go/pkg/oauth2/types/transport"

	"github.com/Motmedel/github_osint/pkg/domain_search"
	"github.com/Motmedel/github_osint/pkg/github"
	"github.com/Motmedel/github_osint/pkg/github/github_config"
	"github.com/Motmedel/github_osint/pkg/github/types/commit"
	"github.com/Motmedel/github_osint/pkg/github/types/repository"
)

// defaultMaxScanGigabytes lets a search of the commits dataset through, about 130 GB, and nothing of GH Archive
// beyond its first years, so that a search of the larger ones is asked for knowingly.
const defaultMaxScanGigabytes = 150

// maxMaxScanGigabytes is the largest scan limit taken: far more than the datasets hold, and far less than what no
// longer fits in a number of bytes.
const maxMaxScanGigabytes = 1_000_000

// defaultPeriods are the years of GH Archive in which most commits were made with an address of one's own, before
// GitHub's noreply addresses, and which are the cheapest to search.
const defaultPeriods = "2011-2015"

// accessTokenVariables are the environment variables a Google access token is taken from, in order, as gcloud and
// the tools that run a command with a token of theirs set them.
var accessTokenVariables = []string{"GOOGLE_OAUTH_ACCESS_TOKEN", "CLOUDSDK_AUTH_ACCESS_TOKEN"}

var (
	errScanLimitExceeded = errors.New("scan limit exceeded")
	errNotFree           = errors.New("not free")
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

// matchPrinter writes what a domain search finds: the repositories, each on a line the first time it is met, or, in
// detail, every match on a line of tab-separated fields.
type matchPrinter struct {
	writer  io.Writer
	details bool
	seen    map[string]struct{}
	// unnamed counts the matches in pushes the dataset has no repository name for, which only the details show.
	unnamed int
}

// field is a value as a field of a tab-separated line: on one line, with no tab of its own, and with no other
// control character either. The values are what anyone wrote in a commit, and are written to a terminal, which
// would act on an escape sequence in one.
func field(value string) string {
	return strings.Join(strings.FieldsFunc(value, unicode.IsControl), " ")
}

// date is a time as its day, or nothing where there is no time.
func date(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.Format(time.DateOnly)
}

// print writes the lines of the matches.
func (printer *matchPrinter) print(matches []*domain_search.Match) {
	if printer.seen == nil {
		printer.seen = make(map[string]struct{})
	}

	for _, match := range matches {
		if match == nil {
			continue
		}

		if printer.details {
			repositoryName := match.Repository
			if repositoryName == "" {
				repositoryName = "?"
			}

			// A line that cannot be written, to a closed pipe say, is not worth ending the search over.
			_, _ = fmt.Fprintln(printer.writer, strings.Join(
				[]string{
					field(repositoryName),
					field(match.Role),
					field(match.EmailAddress),
					field(match.Name),
					field(strings.Join(match.Pushers, ",")),
					strconv.Itoa(match.Commits),
					date(match.First),
					date(match.Last),
				},
				"\t",
			))
			continue
		}

		if match.Repository == "" {
			printer.unnamed++
			continue
		}
		if _, ok := printer.seen[match.Repository]; ok {
			continue
		}
		printer.seen[match.Repository] = struct{}{}

		_, _ = fmt.Fprintln(printer.writer, field(match.Repository))
	}
}

// newDomainSearch returns the search for a domain's commits in a dataset, over the periods where the dataset is
// GH Archive.
func newDomainSearch(domain string, dataset string, periods string) (*domain_search.Search, error) {
	switch dataset {
	case domain_search.DatasetCommits:
		search, err := domain_search.NewCommitsSearch(domain)
		if err != nil {
			return nil, fmt.Errorf("new commits search: %w", err)
		}

		return search, nil
	case domain_search.DatasetArchive:
		tables, err := domain_search.ParsePeriods(periods)
		if err != nil {
			return nil, fmt.Errorf("parse periods: %w", err)
		}

		search, err := domain_search.NewArchiveSearch(domain, tables)
		if err != nil {
			return nil, fmt.Errorf("new archive search: %w", err)
		}

		return search, nil
	default:
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: not a dataset", altshiftErrors.ErrValidationError),
			dataset,
		)
	}
}

// checkDomainOptions refuses the options of a domain search that would have it do other than what was asked for:
// periods given for a dataset that has none, which would be passed over and the whole dataset searched instead, and
// a scan limit that allows nothing.
func checkDomainOptions(dataset string, periodsGiven bool, maxScanGigabytes int) error {
	if periodsGiven && dataset != domain_search.DatasetArchive {
		return altshiftErrors.NewWithTrace(
			fmt.Errorf(
				"%w: --periods are of the %s dataset, and the dataset is %s",
				altshiftErrors.ErrValidationError, domain_search.DatasetArchive, dataset,
			),
		)
	}
	if maxScanGigabytes <= 0 || maxScanGigabytes > maxMaxScanGigabytes {
		return altshiftErrors.NewWithTrace(
			fmt.Errorf(
				"%w: --max-scan-gb is not between 1 and %d",
				altshiftErrors.ErrValidationError, maxMaxScanGigabytes,
			),
			maxScanGigabytes,
		)
	}

	return nil
}

// domainSearchOptions are how a search for a domain's commits is to be run, if at all.
type domainSearchOptions struct {
	// maxScanGigabytes is the most the search may scan.
	maxScanGigabytes int
	// dryRun stops at saying what the search would scan and cost.
	dryRun bool
	// freeOnly refuses a search that what is left of the month's free allowance does not cover.
	freeOnly bool
	// assumeYes runs the search without asking first.
	assumeYes bool
	// answers is where the answer to the question whether to run the search is read from, and question where the
	// question is written.
	answers  io.Reader
	question io.Writer
	now      time.Time
}

// confirmed asks a question and reports whether the answer read was yes. No answer, as when nothing is there to
// give one, is a no.
func confirmed(question io.Writer, answers io.Reader, text string) bool {
	_, _ = fmt.Fprint(question, text+" [y/N] ")

	var answer string
	if answers != nil {
		answer, _ = bufio.NewReader(answers).ReadString('\n')
	}
	// An answer typed ends the question's line; with none, or one cut short, the line is still to be ended.
	if !strings.HasSuffix(answer, "\n") {
		_, _ = fmt.Fprintln(question)
	}

	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

// searchDomain says what a search for a domain's commits would scan and what it would cost, given what the project's
// queries have used of the month's free allowance, and asks whether to run it. It runs the search and prints what it
// finds unless it is a dry run, would scan more than the limit, would cost something where only a free search is
// wanted, or the answer is no.
func searchDomain(
	ctx context.Context,
	searcher *domain_search.Searcher,
	search *domain_search.Search,
	options *domainSearchOptions,
	printer *matchPrinter,
) error {
	scanBytes, err := searcher.Estimate(ctx, search)
	if err != nil {
		return altshiftErrors.New(fmt.Errorf("estimate: %w", err))
	}

	// What the search costs is known only as far as what the month's queries have used is.
	costKnown := true
	usedBytes, err := searcher.BilledThisMonth(ctx, options.now)
	if err != nil {
		if options.freeOnly {
			return altshiftErrors.New(fmt.Errorf("billed this month: %w", err))
		}

		costKnown = false
		slog.WarnContext(
			altshiftContext.WithError(ctx, altshiftErrors.New(fmt.Errorf("billed this month: %w", err))),
			"What the project's queries have used of the month's free tebibyte could not be looked up.",
		)
	}

	billedBytes := domain_search.BilledBytes(scanBytes, usedBytes)
	switch {
	case !costKnown:
		slog.Info(fmt.Sprintf(
			"The search scans %.1f GB, billed at about $%.2f where the month's free tebibyte is used up.",
			domain_search.Gigabytes(scanBytes), domain_search.Dollars(scanBytes),
		))
	case billedBytes == 0:
		slog.Info(fmt.Sprintf(
			"The search scans %.1f GB. The project's queries this month have used %.1f GB of the free tebibyte, "+
				"which leaves %.1f GB, so the search is free.",
			domain_search.Gigabytes(scanBytes), domain_search.Gigabytes(usedBytes),
			domain_search.Gigabytes(domain_search.FreeBytes(usedBytes)),
		))
	default:
		slog.Info(fmt.Sprintf(
			"The search scans %.1f GB. The project's queries this month have used %.1f GB of the free tebibyte, "+
				"which leaves %.1f GB, so the search costs about $%.2f.",
			domain_search.Gigabytes(scanBytes), domain_search.Gigabytes(usedBytes),
			domain_search.Gigabytes(domain_search.FreeBytes(usedBytes)), domain_search.Dollars(billedBytes),
		))
	}
	if options.dryRun {
		return nil
	}

	maxBytes := domain_search.GigabytesToBytes(options.maxScanGigabytes)
	if scanBytes > maxBytes {
		return altshiftErrors.NewWithTrace(
			fmt.Errorf(
				"%w: the search scans %.1f GB and --max-scan-gb allows %d",
				errScanLimitExceeded, domain_search.Gigabytes(scanBytes), options.maxScanGigabytes,
			),
		)
	}
	if options.freeOnly && billedBytes > 0 {
		return altshiftErrors.NewWithTrace(
			fmt.Errorf(
				"%w: %.1f GB of the search is beyond the month's free tebibyte",
				errNotFree, domain_search.Gigabytes(billedBytes),
			),
		)
	}

	if !options.assumeYes && !confirmed(options.question, options.answers, "Run the search?") {
		slog.Info("The search was not run. --yes runs it without asking.")

		return nil
	}

	if _, err := searcher.Run(ctx, search, maxBytes, printer.print); err != nil {
		return altshiftErrors.New(fmt.Errorf("run: %w", err))
	}

	if printer.unnamed > 0 {
		slog.Warn(fmt.Sprintf(
			"%d matches are in pushes the dataset has no repository name for. --details lists them.",
			printer.unnamed,
		))
	}

	return nil
}

// environmentTokenSource returns a source of the Google access token in the environment, the first of
// accessTokenVariables that is set, or nil where none is.
func environmentTokenSource(getenv func(string) string) token_source.TokenSource {
	for _, variable := range accessTokenVariables {
		if accessToken := getenv(variable); accessToken != "" {
			return token_source.NewStatic(&oauth2Token.Token{AccessToken: accessToken})
		}
	}

	return nil
}

// newBigQueryClient returns a BigQuery client that authenticates with the access token in the environment, where
// there is one, and otherwise with Google's application default credentials.
func newBigQueryClient(ctx context.Context) (*bigquery.Client, error) {
	source := environmentTokenSource(os.Getenv)
	if source == nil {
		var err error
		source, err = gcp.NewClient().FindDefaultCredentials(ctx, []string{bigquery.Scope})
		if err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("find default credentials: %w", err))
		}
	}

	return bigquery.NewClient(
		bigquery_config.WithFetchOptions(
			fetch_config.WithHttpClient(&http.Client{Transport: &transport.Transport{Source: source}}),
		),
	), nil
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
	var domain string
	var project string
	var dataset string
	var periods string
	var maxScanGigabytes int
	var dryRun bool
	var details bool
	var freeOnly bool
	var assumeYes bool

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
	periodsOption := option.WithDefault(
		option.NewStringOption(0, "periods", "The periods of GH Archive to search, for the archive dataset only: years (2015), months (201506) and ranges of either (2011-2015), separated by commas. A year from 2020 on is 3000 to 5000 GB.", false, &periods),
		defaultPeriods,
	)
	domainGroup := &argument_parser.Group{
		Title: "Searching for a domain's commits",
		Options: []option.Option{
			option.NewStringOption('d', "domain", "The domain whose email addresses' commits to search for, its subdomains included. The repositories they are in are listed.", false, &domain),
			option.NewStringOption('P', "project", "The Google Cloud project the BigQuery queries are billed to.", false, &project),
			option.WithDefault(
				option.WithChoices(
					option.NewStringOption('D', "dataset", "The dataset to search: commits, the commits of the repositories with an open-source licence, authored or committed, or archive, GH Archive's record of every public push until October 2025, with the authors of at most twenty commits a push.", false, &dataset),
					domain_search.DatasetCommits, domain_search.DatasetArchive,
				),
				domain_search.DatasetCommits,
			),
			periodsOption,
			option.WithDefault(
				option.NewIntOption(0, "max-scan-gb", "The most gigabytes a search may scan, which is what it is billed for. A search that would scan more is not run.", false, &maxScanGigabytes),
				strconv.Itoa(defaultMaxScanGigabytes),
			),
			option.NewBoolOption('n', "dry-run", "Say what the search would scan and cost, and do not run it. This costs nothing.", false, &dryRun),
			option.NewBoolOption(0, "free", "Do not run a search that what is left of the month's free tebibyte does not cover in full.", false, &freeOnly),
			option.NewBoolOption('y', "yes", "Run the search without asking first.", false, &assumeYes),
			option.NewBoolOption(0, "details", "List every match rather than the repositories, as tab-separated fields: repository, author or committer, email address, name, the accounts that pushed, commits, first date and last date.", false, &details),
		},
	}

	parser := &argument_parser.Parser{
		Description: "List the authors that appear in the commit history of a user's repositories, " +
			"or where on GitHub the commits authored or committed with an email address, " +
			"or with the addresses of a domain, are.\n\n" +
			"The information is obtained by making requests with the GitHub REST API. " +
			"One must authenticate using a personal access token to avoid traffic limitations.\n" +
			"A user's repositories are scanned in all branches. " +
			"In case the repository is forked, only commits made after the fork date are examined.\n" +
			"An email address is looked up with GitHub's commit search, which covers default branches only " +
			"and leaves out most forks.\n" +
			"A domain is looked up in public BigQuery datasets instead, with no GitHub token, as GitHub's search " +
			"takes whole addresses only. BigQuery bills the project for what a query scans, whatever it finds, " +
			"beyond a tebibyte a month that is free. What is left of that is worked out from the queries the " +
			"project has run in the month; the allowance is the billing account's, so the queries of its other " +
			"projects, which are not seen, draw on it too. A search is run once it has been said what it costs " +
			"and the question whether to run it has been answered with a yes. " +
			"It is authenticated to with the access token in GOOGLE_OAUTH_ACCESS_TOKEN or " +
			"CLOUDSDK_AUTH_ACCESS_TOKEN, or else with the application default credentials. " +
			"The datasets hash what is before the at sign in most addresses, so a search finds repositories, " +
			"names and accounts rather than addresses.",
		Options: slices.Concat(
			[]option.Option{
				option.NewStringOption('t', "access-token", "A GitHub personal access token. Required unless a domain is searched for.", false, &accessToken),
			},
			userGroup.Options,
			emailAddressGroup.Options,
			domainGroup.Options,
		),
		Groups: []*argument_parser.Group{userGroup, emailAddressGroup, domainGroup},
		ExclusiveGroups: []*argument_parser.ExclusiveGroup{
			{Groups: []*argument_parser.Group{userGroup, emailAddressGroup, domainGroup}, Required: true},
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

	ctx := context.Background()

	if domain != "" {
		if project == "" {
			fmt.Fprintln(os.Stderr, "--domain takes --project, the Google Cloud project the queries are billed to.")
			os.Exit(1)
		}

		if err := checkDomainOptions(dataset, parser.Given(periodsOption), maxScanGigabytes); err != nil {
			logger.FatalWithExitingMessage(
				"The options of the search for the domain's commits do not go together.",
				altshiftErrors.New(fmt.Errorf("check domain options: %w", err), dataset, periods, maxScanGigabytes),
			)
		}

		search, err := newDomainSearch(domain, dataset, periods)
		if err != nil {
			logger.FatalWithExitingMessage(
				"An error occurred when preparing the search for the domain's commits.",
				altshiftErrors.New(fmt.Errorf("new domain search: %w", err), domain, dataset, periods),
			)
		}

		bigQueryClient, err := newBigQueryClient(ctx)
		if err != nil {
			logger.FatalWithExitingMessage(
				"An error occurred when obtaining Google credentials.",
				altshiftErrors.New(fmt.Errorf("new bigquery client: %w", err)),
			)
		}

		searcher := &domain_search.Searcher{Client: bigQueryClient, Project: project}
		printer := &matchPrinter{writer: os.Stdout, details: details}
		searchOptions := &domainSearchOptions{
			maxScanGigabytes: maxScanGigabytes,
			dryRun:           dryRun,
			freeOnly:         freeOnly,
			assumeYes:        assumeYes,
			answers:          os.Stdin,
			question:         os.Stderr,
			now:              time.Now(),
		}
		if err := searchDomain(ctx, searcher, search, searchOptions, printer); err != nil {
			logger.FatalWithExitingMessage(
				"An error occurred when searching for the domain's commits.",
				altshiftErrors.New(fmt.Errorf("search domain: %w", err), domain, dataset),
			)
		}

		return
	}

	if accessToken == "" {
		fmt.Fprintln(os.Stderr, "--access-token is required unless a domain is searched for.")
		os.Exit(1)
	}
	if repoUser == "" && emailAddress == "" {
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
