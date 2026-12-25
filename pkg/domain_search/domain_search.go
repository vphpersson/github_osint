// Package domain_search finds where on GitHub the commits made with the email addresses of a domain are, which
// GitHub's own commit search cannot: it takes a whole address. The commits are looked for in two public BigQuery
// datasets instead, with queries billed to the caller's Google Cloud project by what they scan.
//
// Both datasets keep an address's domain and replace what is before the at sign with a hash, in the years looked at
// so far. A search therefore finds repositories, author names and the accounts that pushed, not the addresses.
package domain_search

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery/types/query_parameter"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery/types/query_request"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery/types/table_row"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery/types/table_schema"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
)

const (
	// DatasetCommits is bigquery-public-data.github_repos.commits: the commits of the repositories GitHub found an
	// open-source licence in, with author and committer in columns of their own, so a search scans little.
	DatasetCommits = "commits"
	// DatasetArchive is GH Archive, githubarchive: every public push, in any repository and branch, with at most
	// twenty of its commits and their authors. A search scans the whole payload of every event in its periods.
	DatasetArchive = "archive"

	// DollarsPerTebibyte is what BigQuery bills an on-demand query for each tebibyte it scans, in the US multi-region
	// the public datasets are in, as of December 2026. The first tebibyte of a month is free.
	DollarsPerTebibyte = 6.25

	// FreeBytesPerMonth is what a billing account's on-demand queries may scan in a month before they are billed.
	FreeBytesPerMonth = bytesPerTebibyte

	bytesPerGigabyte = 1_000_000_000
	bytesPerTebibyte = 1 << 40

	// maxPeriods keeps a mistyped range from becoming a query over hundreds of tables.
	maxPeriods = 120

	// firstYear is the year GH Archive starts in.
	firstYear = 2011
	lastYear  = 2099
)

var ErrUnexpectedRow = errors.New("unexpected row")

// columns are the columns of every query's result, in order.
var columns = []string{"repository", "role", "email", "name", "pushers", "commits", "first", "last"}

// domainPattern is a domain name of letters, digits and hyphens: nothing a regular expression or a query reads as
// anything but itself, once its dots are quoted.
var domainPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)

// Match is the commits one name made with one email address in one repository.
type Match struct {
	// Repository is the repository's full name, owner/name. GH Archive has only the name for some pushes before
	// 2015, and nothing for others.
	Repository string
	// Role is author or committer. GH Archive has authors only.
	Role string
	// EmailAddress is the address as the dataset has it, lowercased: its local part is a hash where the dataset
	// hashes it.
	EmailAddress string
	Name         string
	// Pushers are the logins of the accounts that pushed the commits, which GH Archive alone has.
	Pushers []string
	// Commits counts the commits, or, in GH Archive, the times a push listed one, which is more where a commit was
	// pushed to several branches.
	Commits int
	First   time.Time
	Last    time.Time
}

// Search is a query for a domain's commits in one dataset.
type Search struct {
	request *query_request.Request
}

// emailPattern returns the regular expression, in RE2 syntax, matching the at sign and domain of an address at the
// domain or at a subdomain of it, whatever its case. The domain is refused unless it is a plain domain name.
func emailPattern(domain string) (string, error) {
	domain = strings.ToLower(domain)
	if domain == "" {
		return "", altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: %w", altshiftErrors.ErrValidationError, empty_error.New("domain")),
		)
	}
	if len(domain) > 253 || !domainPattern.MatchString(domain) {
		return "", altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: not a domain name", altshiftErrors.ErrValidationError),
			domain,
		)
	}

	return `(?i)@(?:[a-z0-9-]+\.)*` + regexp.QuoteMeta(domain), nil
}

// ParsePeriods returns the GH Archive tables of the periods in a comma-separated list, each a year (2015), a month
// (201506) or a range of either (2011-2015, 202501-202503): a table a year, year.2015, and a table a month,
// month.201506. A period is as cheap to search as it is short. A period named twice, or a month of a year that is
// named too, is refused: its pushes would be scanned, billed and counted twice.
func ParsePeriods(periods string) ([]string, error) {
	var tables []string
	years := make(map[int]struct{})
	months := make(map[int]map[int]struct{})
	overlapping := func(item string) error {
		return altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: a period is named more than once", altshiftErrors.ErrValidationError),
			item,
		)
	}
	for item := range strings.SplitSeq(periods, ",") {
		item = strings.TrimSpace(item)
		from, to, isRange := strings.Cut(item, "-")
		if !isRange {
			to = from
		}

		fromYear, fromMonth, err := parsePeriod(from)
		if err != nil {
			return nil, err
		}
		toYear, toMonth, err := parsePeriod(to)
		if err != nil {
			return nil, err
		}
		// A year and a month are tables of different kinds, and a range from one to the other names neither.
		if (fromMonth == 0) != (toMonth == 0) || toYear < fromYear || (toYear == fromYear && toMonth < fromMonth) {
			return nil, altshiftErrors.NewWithTrace(
				fmt.Errorf("%w: not a range of years or of months", altshiftErrors.ErrValidationError),
				item,
			)
		}

		for year, month := fromYear, fromMonth; year < toYear || (year == toYear && month <= toMonth); {
			if len(tables) == maxPeriods {
				return nil, altshiftErrors.NewWithTrace(
					fmt.Errorf("%w: more than %d periods", altshiftErrors.ErrValidationError, maxPeriods),
					periods,
				)
			}

			_, yearNamed := years[year]
			if month == 0 {
				if yearNamed || len(months[year]) != 0 {
					return nil, overlapping(item)
				}
				years[year] = struct{}{}

				tables = append(tables, fmt.Sprintf("year.%04d", year))
				year++
				continue
			}

			if _, monthNamed := months[year][month]; yearNamed || monthNamed {
				return nil, overlapping(item)
			}
			if months[year] == nil {
				months[year] = make(map[int]struct{})
			}
			months[year][month] = struct{}{}

			tables = append(tables, fmt.Sprintf("month.%04d%02d", year, month))
			if month++; month > 12 {
				year, month = year+1, 1
			}
		}
	}

	return tables, nil
}

// parsePeriod returns the year of a period and its month, 0 where the period is a whole year.
func parsePeriod(period string) (int, int, error) {
	invalid := func() (int, int, error) {
		return 0, 0, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: not a year (2015) or a month (201506)", altshiftErrors.ErrValidationError),
			period,
		)
	}

	// Atoi alone would take a sign.
	if (len(period) != 4 && len(period) != 6) || strings.Trim(period, "0123456789") != "" {
		return invalid()
	}

	year, err := strconv.Atoi(period[:4])
	if err != nil || year < firstYear || year > lastYear {
		return invalid()
	}
	if len(period) == 4 {
		return year, 0, nil
	}

	month, err := strconv.Atoi(period[4:])
	if err != nil || month < 1 || month > 12 {
		return invalid()
	}

	return year, month, nil
}

// commitsQuery reads each commit once, as its author and as its committer, in every repository it is in. A commit
// dated beyond what a timestamp holds, which git allows, counts with no date rather than failing the query.
const commitsQuery = `SELECT
  repository,
  who.role AS role,
  LOWER(who.email) AS email,
  who.name AS name,
  '' AS pushers,
  COUNT(*) AS commits,
  MIN(SAFE.TIMESTAMP_SECONDS(who.seconds)) AS first,
  MAX(SAFE.TIMESTAMP_SECONDS(who.seconds)) AS last
FROM ` + "`bigquery-public-data.github_repos.commits`" + ` AS c,
  UNNEST(c.repo_name) AS repository,
  UNNEST([
    STRUCT('author' AS role, c.author.email AS email, c.author.name AS name, c.author.time_sec AS seconds),
    STRUCT('committer', c.committer.email, c.committer.name, c.committer.time_sec)
  ]) AS who
WHERE REGEXP_CONTAINS(who.email, @address)
GROUP BY repository, role, email, name
ORDER BY repository, role, email, name`

// archiveTableQuery selects the pushes of one GH Archive table that hold an address of the domain. The repository's
// full name is the name itself from 2015 on, and before that sometimes the name, sometimes only in the URL, and
// sometimes nowhere.
const archiveTableQuery = `  SELECT
    CASE
      WHEN STRPOS(repo.name, '/') > 0 THEN repo.name
      ELSE COALESCE(REGEXP_EXTRACT(repo.url, r'github\.[a-z]+/(?:repos/)?([^/]+/[^/]+)$'), repo.name, '')
    END AS repository,
    NULLIF(actor.login, '') AS pusher,
    created_at,
    payload
  FROM ` + "`githubarchive.%s`" + `
  WHERE type = 'PushEvent' AND REGEXP_CONTAINS(payload, @quoted)`

// archiveQuery reads the commits a push lists: under commits, each with an author, from 2015 on, and before that
// under shas, each a list of the commit's hash, author address, message and author name.
const archiveQuery = `SELECT
  repository,
  'author' AS role,
  author.email AS email,
  author.name AS name,
  ARRAY_TO_STRING(ARRAY_AGG(DISTINCT pusher IGNORE NULLS ORDER BY pusher LIMIT 20), ',') AS pushers,
  COUNT(*) AS commits,
  MIN(created_at) AS first,
  MAX(created_at) AS last
FROM (
%s
) AS push,
  UNNEST(ARRAY_CONCAT(
    ARRAY(
      SELECT AS STRUCT LOWER(JSON_VALUE(entry, '$.author.email')) AS email, JSON_VALUE(entry, '$.author.name') AS name
      FROM UNNEST(JSON_EXTRACT_ARRAY(push.payload, '$.commits')) AS entry
    ),
    ARRAY(
      SELECT AS STRUCT LOWER(JSON_VALUE(entry, '$[1]')) AS email, JSON_VALUE(entry, '$[3]') AS name
      FROM UNNEST(JSON_EXTRACT_ARRAY(push.payload, '$.shas')) AS entry
    )
  )) AS author
WHERE REGEXP_CONTAINS(author.email, @address)
GROUP BY repository, role, email, name
ORDER BY repository, role, email, name`

// NewCommitsSearch returns the search for a domain's commits, authored or committed, in the commits dataset.
func NewCommitsSearch(domain string) (*Search, error) {
	pattern, err := emailPattern(domain)
	if err != nil {
		return nil, err
	}

	return &Search{
		request: query_request.NewStandardSql(commitsQuery, query_parameter.NewString("address", pattern+"$")),
	}, nil
}

// NewArchiveSearch returns the search for a domain's commits in the pushes of the given GH Archive tables, as
// ParsePeriods names them.
func NewArchiveSearch(domain string, tables []string) (*Search, error) {
	pattern, err := emailPattern(domain)
	if err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: %w", altshiftErrors.ErrValidationError, empty_error.New("tables")),
		)
	}

	tableQueries := make([]string, 0, len(tables))
	for _, table := range tables {
		// A table's name goes into the query's text, where a parameter cannot, so nothing but a name gets there.
		if !tablePattern.MatchString(table) {
			return nil, altshiftErrors.NewWithTrace(
				fmt.Errorf("%w: not a table of GH Archive", altshiftErrors.ErrValidationError),
				table,
			)
		}
		tableQueries = append(tableQueries, fmt.Sprintf(archiveTableQuery, table))
	}

	return &Search{
		request: query_request.NewStandardSql(
			fmt.Sprintf(archiveQuery, strings.Join(tableQueries, "\n  UNION ALL\n")),
			query_parameter.NewString("address", pattern+"$"),
			// In a payload the address is a JSON string, which ends at a quotation mark. Matching that far keeps
			// out the pushes that merely mention a longer domain ending in this one.
			query_parameter.NewString("quoted", pattern+`"`),
		),
	}, nil
}

var tablePattern = regexp.MustCompile(`^(?:year\.[0-9]{4}|month\.[0-9]{6})$`)

// Searcher runs searches, billed to a Google Cloud project.
type Searcher struct {
	Client  *bigquery.Client
	Project string
}

// request returns a copy of the search's request, for a run of its own.
func (searcher *Searcher) request(search *Search) (*query_request.Request, error) {
	if searcher.Client == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("client"))
	}
	if search == nil || search.request == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("search"))
	}
	request := *search.request

	return &request, nil
}

// Estimate returns the bytes the search would scan, which is what it would be billed for. Asking costs nothing.
func (searcher *Searcher) Estimate(ctx context.Context, search *Search) (int64, error) {
	request, err := searcher.request(search)
	if err != nil {
		return 0, err
	}
	request.DryRun = true

	response, err := searcher.Client.Query(ctx, searcher.Project, request)
	if err != nil {
		return 0, altshiftErrors.New(fmt.Errorf("query: %w", err))
	}

	return response.TotalBytesProcessed, nil
}

// pacific is the time zone Google's billing months are kept in, without its daylight saving time, which a month's
// first hours are told apart well enough without.
var pacific = time.FixedZone("PST", -8*60*60)

// monthStart returns when the month now is in began, by the earlier of UTC and Pacific time. Which of them the free
// allowance is renewed by is not documented, and counting from the earlier counts more as used, never less.
func monthStart(now time.Time) time.Time {
	start := func(location *time.Location) time.Time {
		local := now.In(location)

		return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, location)
	}

	utcStart, pacificStart := start(time.UTC), start(pacific)
	if pacificStart.Before(utcStart) {
		return pacificStart
	}

	return utcStart
}

// BilledThisMonth returns the bytes the project's queries have been billed for in the month now is in, whoever ran
// them, from the project's list of jobs. Asking runs no query and costs nothing; it takes bigquery.jobs.listAll.
//
// FreeBytesPerMonth less this is what is left of the month's free allowance, as far as one project can tell: the
// allowance belongs to the billing account, and the queries of its other projects draw on it unseen from here.
func (searcher *Searcher) BilledThisMonth(ctx context.Context, now time.Time) (int64, error) {
	if searcher.Client == nil {
		return 0, altshiftErrors.NewWithTrace(nil_error.New("client"))
	}

	jobs, err := searcher.Client.ListJobs(
		ctx,
		searcher.Project,
		url.Values{
			"allUsers":        {"true"},
			"minCreationTime": {strconv.FormatInt(monthStart(now).UnixMilli(), 10)},
			"maxResults":      {"1000"},
		},
	)
	if err != nil {
		return 0, altshiftErrors.New(fmt.Errorf("list jobs: %w", err))
	}

	var billedBytes int64
	for _, job := range jobs {
		billedBytes += job.BytesBilled()
	}

	return billedBytes, nil
}

// BilledBytes returns how many of the bytes a search scans are billed, where the month's queries have been billed
// billedBytes already: those beyond what is left of the free allowance.
func BilledBytes(scanBytes int64, billedBytes int64) int64 {
	return max(0, scanBytes-FreeBytes(billedBytes))
}

// FreeBytes returns what is left of the month's free allowance, where its queries have been billed billedBytes.
func FreeBytes(billedBytes int64) int64 {
	return max(0, FreeBytesPerMonth-max(0, billedBytes))
}

// Run runs the search and hands what it finds to onMatches, a page at a time, ordered by repository. It returns the
// bytes the search scanned, which is what it is billed for, rounded up. BigQuery is told to refuse the search,
// unbilled, where that would be more than maxBytes, which has to be positive: left out, there would be no limit.
// Estimate says beforehand whether the search would be refused.
func (searcher *Searcher) Run(
	ctx context.Context,
	search *Search,
	maxBytes int64,
	onMatches func(matches []*Match),
) (int64, error) {
	if maxBytes <= 0 {
		return 0, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: max bytes must be positive", altshiftErrors.ErrValidationError),
			maxBytes,
		)
	}

	request, err := searcher.request(search)
	if err != nil {
		return 0, err
	}
	request.MaximumBytesBilled = maxBytes
	request.MaxResults = 10000

	response, err := searcher.Client.QueryFunc(
		ctx,
		searcher.Project,
		request,
		func(schema *table_schema.Schema, rows []*table_row.Row) error {
			if err := checkSchema(schema); err != nil {
				return err
			}

			matches := make([]*Match, 0, len(rows))
			for _, row := range rows {
				match, err := rowMatch(row)
				if err != nil {
					return err
				}
				matches = append(matches, match)
			}
			if onMatches != nil {
				onMatches(matches)
			}

			return nil
		},
	)
	if err != nil {
		return 0, altshiftErrors.New(fmt.Errorf("query func: %w", err))
	}

	return response.TotalBytesProcessed, nil
}

// checkSchema reports a result whose columns are not the ones the queries select, in their order.
func checkSchema(schema *table_schema.Schema) error {
	if schema == nil {
		return altshiftErrors.NewWithTrace(nil_error.New("schema"))
	}
	if len(schema.Fields) != len(columns) {
		return altshiftErrors.NewWithTrace(fmt.Errorf("%w: %d columns", ErrUnexpectedRow, len(schema.Fields)))
	}
	for i, field := range schema.Fields {
		if field == nil || field.Name != columns[i] {
			return altshiftErrors.NewWithTrace(fmt.Errorf("%w: column %d is not %s", ErrUnexpectedRow, i, columns[i]))
		}
	}

	return nil
}

// rowMatch reads a row of a query's result.
func rowMatch(row *table_row.Row) (*Match, error) {
	if row == nil || len(row.F) != len(columns) {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: not %d cells", ErrUnexpectedRow, len(columns)))
	}

	// A NULL, as the name of a commit that has none, reads as empty.
	values := make([]string, len(row.F))
	for i, cell := range row.F {
		values[i], _ = cell.String()
	}

	commits, err := strconv.Atoi(values[5])
	if err != nil {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: strconv atoi: %w", ErrUnexpectedRow, err), values[5])
	}
	first, err := parseTimestamp(values[6])
	if err != nil {
		return nil, err
	}
	last, err := parseTimestamp(values[7])
	if err != nil {
		return nil, err
	}

	var pushers []string
	if values[4] != "" {
		pushers = strings.Split(values[4], ",")
	}

	return &Match{
		Repository:   values[0],
		Role:         values[1],
		EmailAddress: values[2],
		Name:         values[3],
		Pushers:      pushers,
		Commits:      commits,
		First:        first,
		Last:         last,
	}, nil
}

// parseTimestamp reads a TIMESTAMP as the REST API writes it: the seconds since the epoch, as a decimal number that
// may be in scientific notation. An empty one is the zero time.
func parseTimestamp(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}

	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return time.Time{}, altshiftErrors.NewWithTrace(fmt.Errorf("%w: not a timestamp", ErrUnexpectedRow), value)
	}

	whole, fraction := math.Modf(seconds)

	return time.Unix(int64(whole), int64(fraction*1e9)).UTC(), nil
}

// Gigabytes is a number of bytes in gigabytes, as BigQuery's console shows what a query scans.
func Gigabytes(bytes int64) float64 {
	return float64(bytes) / bytesPerGigabyte
}

// Dollars is what a query scanning the bytes is billed, before the month's free tebibyte.
func Dollars(bytes int64) float64 {
	return float64(bytes) / bytesPerTebibyte * DollarsPerTebibyte
}

// GigabytesToBytes is a number of gigabytes in bytes.
func GigabytesToBytes(gigabytes int) int64 {
	return int64(gigabytes) * bytesPerGigabyte
}
