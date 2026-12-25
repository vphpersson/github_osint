package domain_search

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/bigquery/bigquery_config"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	altshiftHttpErrors "github.com/altshiftab/utils_go/pkg/http/errors"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
)

func TestEmailPattern(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		domain        string
		expectedError bool
		// matching and other are addresses the pattern, anchored at its end as the queries anchor it, is to match
		// and not to match.
		matching []string
		other    []string
	}{
		{
			name:     "domain",
			domain:   "corp.example",
			matching: []string{"user@corp.example", "user@mail.corp.example", "USER@CORP.EXAMPLE", "user@a.b.corp.example"},
			other: []string{
				// A longer domain that ends in this one, and one that this one begins.
				"user@notcorp.example", "user@corp.example.test",
				"user@other.example", "user@corpxexample", "corp.example", "user@.corp.example.",
				"user@sub_domain.corp.example",
			},
		},
		{
			name:     "uppercase domain",
			domain:   "Example.COM",
			matching: []string{"user@example.com"},
			other:    []string{"user@example.org"},
		},
		{
			name:     "hyphens and digits",
			domain:   "my-host2.example",
			matching: []string{"user@my-host2.example"},
			other:    []string{"user@my_host2.example", "user@myhost2.example"},
		},
		{name: "empty", expectedError: true},
		{name: "no dot", domain: "localhost", expectedError: true},
		{name: "an address", domain: "user@example.com", expectedError: true},
		{name: "a regular expression", domain: "example.(com|org)", expectedError: true},
		{name: "a quotation mark", domain: `example.com"`, expectedError: true},
		{name: "a space", domain: "example.com OR 1", expectedError: true},
		{name: "leading dot", domain: ".example.com", expectedError: true},
		{name: "trailing dot", domain: "example.com.", expectedError: true},
		{name: "leading hyphen", domain: "-example.com", expectedError: true},
		{name: "too long", domain: strings.Repeat("a.", 127) + "com", expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			pattern, err := emailPattern(testCase.domain)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("emailPattern() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if testCase.expectedError {
				if !errors.Is(err, altshiftErrors.ErrValidationError) {
					t.Errorf("error = %v, expected a validation error", err)
				}
				return
			}

			// BigQuery reads the pattern as RE2, as Go does.
			compiled, err := regexp.Compile(pattern + "$")
			if err != nil {
				t.Fatalf("compile %q: %v", pattern, err)
			}
			for _, address := range testCase.matching {
				if !compiled.MatchString(address) {
					t.Errorf("%q does not match %q", pattern, address)
				}
			}
			for _, address := range testCase.other {
				if compiled.MatchString(address) {
					t.Errorf("%q matches %q", pattern, address)
				}
			}
		})
	}
}

func TestParsePeriods(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		periods       string
		expected      []string
		expectedError bool
	}{
		{name: "year", periods: "2015", expected: []string{"year.2015"}},
		{name: "month", periods: "201506", expected: []string{"month.201506"}},
		{name: "years", periods: "2011-2013", expected: []string{"year.2011", "year.2012", "year.2013"}},
		{name: "one year as a range", periods: "2015-2015", expected: []string{"year.2015"}},
		{
			name:     "months across a new year",
			periods:  "202411-202502",
			expected: []string{"month.202411", "month.202412", "month.202501", "month.202502"},
		},
		{
			name:     "list",
			periods:  "2011-2012, 201506,2016",
			expected: []string{"year.2011", "year.2012", "month.201506", "year.2016"},
		},
		{name: "empty", expectedError: true},
		{name: "empty item", periods: "2015,", expectedError: true},
		{name: "a word", periods: "all", expectedError: true},
		{name: "a day", periods: "20150601", expectedError: true},
		{name: "a signed year", periods: "+201", expectedError: true},
		{name: "before the archive", periods: "2010", expectedError: true},
		{name: "month 13", periods: "201513", expectedError: true},
		{name: "month 0", periods: "201500", expectedError: true},
		{name: "backwards", periods: "2015-2011", expectedError: true},
		{name: "months backwards", periods: "201506-201505", expectedError: true},
		{name: "a year to a month", periods: "2015-201606", expectedError: true},
		{name: "a dashed month", periods: "2015-06", expectedError: true},
		{name: "open range", periods: "2015-", expectedError: true},
		{name: "too many", periods: "201101-202512", expectedError: true},
		{name: "a table name", periods: "year.2015", expectedError: true},
		{name: "a year twice", periods: "2015,2015", expectedError: true},
		{name: "a year in a range too", periods: "2014-2016,2015", expectedError: true},
		{name: "a month twice", periods: "201506,201505-201507", expectedError: true},
		{name: "a month of a year named before it", periods: "2015,201501", expectedError: true},
		{name: "a year of a month named before it", periods: "201501,2015", expectedError: true},
		{
			name:     "a month of another year",
			periods:  "2015,201601",
			expected: []string{"year.2015", "month.201601"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			tables, err := ParsePeriods(testCase.periods)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("ParsePeriods() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if testCase.expectedError {
				if !errors.Is(err, altshiftErrors.ErrValidationError) {
					t.Errorf("error = %v, expected a validation error", err)
				}
				return
			}
			if !slices.Equal(tables, testCase.expected) {
				t.Errorf("tables = %q, expected %q", tables, testCase.expected)
			}
		})
	}
}

// parameters are a search's query parameters, by name.
func parameters(search *Search) map[string]string {
	values := make(map[string]string)
	for _, parameter := range search.request.QueryParameters {
		values[parameter.Name] = parameter.ParameterValue.Value
	}

	return values
}

func TestNewCommitsSearch(t *testing.T) {
	t.Parallel()

	search, err := NewCommitsSearch("example.com")
	if err != nil {
		t.Fatalf("NewCommitsSearch() error = %v", err)
	}

	if !strings.Contains(search.request.Query, "`bigquery-public-data.github_repos.commits`") {
		t.Errorf("the query does not name the commits table: %s", search.request.Query)
	}
	// The domain is a parameter, never part of the query's text.
	if strings.Contains(search.request.Query, "example") {
		t.Errorf("the query holds the domain: %s", search.request.Query)
	}
	if search.request.UseLegacySql == nil || *search.request.UseLegacySql {
		t.Error("the query is not sent as GoogleSQL")
	}

	expected := map[string]string{"address": `(?i)@(?:[a-z0-9-]+\.)*example\.com$`}
	if got := parameters(search); len(got) != len(expected) || got["address"] != expected["address"] {
		t.Errorf("parameters = %q, expected %q", got, expected)
	}

	if _, err := NewCommitsSearch("not a domain"); !errors.Is(err, altshiftErrors.ErrValidationError) {
		t.Errorf("NewCommitsSearch() with no domain name: error = %v, expected a validation error", err)
	}
}

func TestNewArchiveSearch(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		domain        string
		tables        []string
		expectedError bool
	}{
		{name: "a year and a month", domain: "example.com", tables: []string{"year.2015", "month.201601"}},
		{name: "no tables", domain: "example.com", expectedError: true},
		{name: "no domain name", domain: "example", tables: []string{"year.2015"}, expectedError: true},
		{name: "a day table", domain: "example.com", tables: []string{"day.20150601"}, expectedError: true},
		{
			name:          "a table that ends the quoting",
			domain:        "example.com",
			tables:        []string{"year.2015` WHERE TRUE --"},
			expectedError: true,
		},
		{name: "another dataset", domain: "example.com", tables: []string{"year.2015.other"}, expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			search, err := NewArchiveSearch(testCase.domain, testCase.tables)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("NewArchiveSearch() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if testCase.expectedError {
				if !errors.Is(err, altshiftErrors.ErrValidationError) {
					t.Errorf("error = %v, expected a validation error", err)
				}
				return
			}

			query := search.request.Query
			for _, table := range testCase.tables {
				if strings.Count(query, "`githubarchive."+table+"`") != 1 {
					t.Errorf("the query does not name %s once: %s", table, query)
				}
			}
			if got := strings.Count(query, "UNION ALL"); got != len(testCase.tables)-1 {
				t.Errorf("the query unites %d times, expected %d", got, len(testCase.tables)-1)
			}
			if strings.Contains(query, "example") || strings.Contains(query, "%!") {
				t.Errorf("the query holds the domain or a formatting mistake: %s", query)
			}

			got := parameters(search)
			if got["address"] != `(?i)@(?:[a-z0-9-]+\.)*example\.com$` || got["quoted"] != `(?i)@(?:[a-z0-9-]+\.)*example\.com"` {
				t.Errorf("parameters = %q", got)
			}
		})
	}
}

// fakeBigQuery answers a dry run with scanBytes and any other query with response, and keeps the requests' bodies.
type fakeBigQuery struct {
	scanBytes string
	response  string
	status    int

	// jobs is the answer to a listing of the project's jobs, which is refused where there is none.
	jobs string

	mutex      sync.Mutex
	bodies     []map[string]any
	jobQueries []url.Values
}

func (fake *fakeBigQuery) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	data, _ := io.ReadAll(request.Body)
	var body map[string]any
	_ = json.Unmarshal(data, &body)

	fake.mutex.Lock()
	fake.bodies = append(fake.bodies, body)
	fake.mutex.Unlock()

	writer.Header().Set("Content-Type", "application/json")
	if request.URL.Path == "/bigquery/v2/projects/test-project/jobs" {
		fake.mutex.Lock()
		fake.jobQueries = append(fake.jobQueries, request.URL.Query())
		fake.mutex.Unlock()

		if fake.jobs == "" {
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = writer.Write([]byte(fake.jobs))
		return
	}
	if request.URL.Path != "/bigquery/v2/projects/test-project/queries" {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	if body["dryRun"] == true {
		_, _ = writer.Write([]byte(`{"jobComplete":true,"totalBytesProcessed":"` + fake.scanBytes + `"}`))
		return
	}
	if fake.status != 0 {
		writer.WriteHeader(fake.status)
		_, _ = writer.Write([]byte(`{"error":{"message":"refused"}}`))
		return
	}
	_, _ = writer.Write([]byte(fake.response))
}

func newSearcher(t *testing.T, fake *fakeBigQuery) *Searcher {
	t.Helper()

	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	baseUrl, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse the server's url: %v", err)
	}

	return &Searcher{
		Client: bigquery.NewClient(
			bigquery_config.WithBaseUrl(baseUrl),
			bigquery_config.WithFetchOptions(fetch_config.WithHttpClient(server.Client())),
		),
		Project: "test-project",
	}
}

const resultSchema = `"schema":{"fields":[{"name":"repository"},{"name":"role"},{"name":"email"},{"name":"name"},` +
	`{"name":"pushers"},{"name":"commits"},{"name":"first"},{"name":"last"}]}`

func TestSearcherEstimate(t *testing.T) {
	t.Parallel()

	fake := &fakeBigQuery{scanBytes: "137800000000"}
	searcher := newSearcher(t, fake)

	search, err := NewCommitsSearch("example.com")
	if err != nil {
		t.Fatalf("NewCommitsSearch() error = %v", err)
	}

	scanBytes, err := searcher.Estimate(t.Context(), search)
	if err != nil {
		t.Fatalf("Estimate() error = %v", err)
	}
	if scanBytes != 137_800_000_000 {
		t.Errorf("Estimate() = %d, expected 137800000000", scanBytes)
	}
	if len(fake.bodies) != 1 || fake.bodies[0]["dryRun"] != true {
		t.Errorf("requests = %v, expected one dry run", fake.bodies)
	}
	// The search is left as it was, to be run for real afterwards.
	if search.request.DryRun {
		t.Error("the search became a dry run")
	}

	if _, err := (&Searcher{Project: "test-project"}).Estimate(t.Context(), search); err == nil {
		t.Error("Estimate() with no client: no error")
	}
	if _, err := searcher.Estimate(t.Context(), nil); err == nil {
		t.Error("Estimate() with no search: no error")
	}
}

func TestSearcherRun(t *testing.T) {
	t.Parallel()

	day := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	}

	testCases := []struct {
		name          string
		response      string
		status        int
		expected      []*Match
		expectedError error
	}{
		{
			name: "matches",
			response: `{"jobComplete":true,` + resultSchema + `,"totalBytesProcessed":"52600000000","rows":[` +
				`{"f":[{"v":"user/repository"},{"v":"author"},{"v":"0123abc@example.com"},{"v":"User Name"},` +
				`{"v":"first-pusher,second-pusher"},{"v":"7"},{"v":"1.4E9"},{"v":"1420070400.0"}]},` +
				`{"f":[{"v":""},{"v":"committer"},{"v":"4567def@mail.example.com"},{"v":null},` +
				`{"v":""},{"v":"1"},{"v":null},{"v":null}]}]}`,
			expected: []*Match{
				{
					Repository:   "user/repository",
					Role:         "author",
					EmailAddress: "0123abc@example.com",
					Name:         "User Name",
					Pushers:      []string{"first-pusher", "second-pusher"},
					Commits:      7,
					First:        time.Unix(1_400_000_000, 0).UTC(),
					Last:         day(2015, time.January, 1),
				},
				{Role: "committer", EmailAddress: "4567def@mail.example.com", Commits: 1},
			},
		},
		{
			name:     "no matches",
			response: `{"jobComplete":true,` + resultSchema + `,"totalBytesProcessed":"52600000000"}`,
		},
		{
			name:          "refused",
			status:        http.StatusBadRequest,
			expectedError: altshiftHttpErrors.ErrNon2xxStatusCode,
		},
		{
			name: "other columns",
			response: `{"jobComplete":true,"schema":{"fields":[{"name":"repository"}]},` +
				`"rows":[{"f":[{"v":"user/repository"}]}]}`,
			expectedError: ErrUnexpectedRow,
		},
		{
			name: "columns in another order",
			response: `{"jobComplete":true,` + strings.Replace(resultSchema, `{"name":"repository"},{"name":"role"}`, `{"name":"role"},{"name":"repository"}`, 1) +
				`,"rows":[{"f":[{"v":"a"},{"v":"a"},{"v":"a"},{"v":"a"},{"v":"a"},{"v":"1"},{"v":"1"},{"v":"1"}]}]}`,
			expectedError: ErrUnexpectedRow,
		},
		{
			name:          "a short row",
			response:      `{"jobComplete":true,` + resultSchema + `,"rows":[{"f":[{"v":"user/repository"}]}]}`,
			expectedError: ErrUnexpectedRow,
		},
		{
			name: "a count that is no number",
			response: `{"jobComplete":true,` + resultSchema + `,"rows":[{"f":[{"v":"a"},{"v":"a"},{"v":"a"},{"v":"a"},` +
				`{"v":"a"},{"v":"many"},{"v":"1"},{"v":"1"}]}]}`,
			expectedError: ErrUnexpectedRow,
		},
		{
			name: "a date that is no timestamp",
			response: `{"jobComplete":true,` + resultSchema + `,"rows":[{"f":[{"v":"a"},{"v":"a"},{"v":"a"},{"v":"a"},` +
				`{"v":"a"},{"v":"1"},{"v":"2015-01-01"},{"v":"1"}]}]}`,
			expectedError: ErrUnexpectedRow,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeBigQuery{response: testCase.response, status: testCase.status}
			searcher := newSearcher(t, fake)

			search, err := NewArchiveSearch("example.com", []string{"year.2015"})
			if err != nil {
				t.Fatalf("NewArchiveSearch() error = %v", err)
			}

			var matches []*Match
			scannedBytes, err := searcher.Run(
				t.Context(),
				search,
				70_000_000_000,
				func(found []*Match) { matches = append(matches, found...) },
			)
			if testCase.expectedError != nil {
				if !errors.Is(err, testCase.expectedError) {
					t.Fatalf("Run() error = %v, expected %v", err, testCase.expectedError)
				}
				return
			}
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}

			if scannedBytes != 52_600_000_000 {
				t.Errorf("scanned bytes = %d, expected 52600000000", scannedBytes)
			}
			if !slices.EqualFunc(matches, testCase.expected, func(a *Match, b *Match) bool {
				return a.Repository == b.Repository && a.Role == b.Role && a.EmailAddress == b.EmailAddress &&
					a.Name == b.Name && slices.Equal(a.Pushers, b.Pushers) && a.Commits == b.Commits &&
					a.First.Equal(b.First) && a.Last.Equal(b.Last)
			}) {
				t.Errorf("matches = %s, expected %s", describe(matches), describe(testCase.expected))
			}

			// The one request is the query itself, which BigQuery is told not to bill beyond the limit.
			if len(fake.bodies) != 1 {
				t.Fatalf("requests = %d, expected 1", len(fake.bodies))
			}
			body := fake.bodies[0]
			if body["maximumBytesBilled"] != "70000000000" {
				t.Errorf("maximumBytesBilled = %#v, expected the string 70000000000", body["maximumBytesBilled"])
			}
			if body["dryRun"] == true || body["useLegacySql"] != false || body["parameterMode"] != "NAMED" {
				t.Errorf("the request is not a GoogleSQL query with named parameters, run for real: %v", body)
			}
		})
	}
}

// TestSearcherRunLimit checks that a search is not sent without a limit on what it may be billed: a limit of zero
// would be left out of the request, which BigQuery reads as none.
func TestSearcherRunLimit(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		maxBytes int64
	}{
		{name: "zero"},
		{name: "negative", maxBytes: -1},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeBigQuery{response: `{"jobComplete":true,` + resultSchema + `}`}
			searcher := newSearcher(t, fake)

			search, err := NewCommitsSearch("example.com")
			if err != nil {
				t.Fatalf("NewCommitsSearch() error = %v", err)
			}

			if _, err := searcher.Run(t.Context(), search, testCase.maxBytes, nil); !errors.Is(err, altshiftErrors.ErrValidationError) {
				t.Errorf("Run() error = %v, expected a validation error", err)
			}
			if len(fake.bodies) != 0 {
				t.Errorf("requests = %d, expected none", len(fake.bodies))
			}
		})
	}
}

// describe writes matches out for a failure's message.
func describe(matches []*Match) string {
	data, _ := json.Marshal(matches)

	return string(data)
}

func TestParseTimestamp(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		value         string
		expected      time.Time
		expectedError bool
	}{
		{name: "scientific notation", value: "1.452835986E9", expected: time.Unix(1_452_835_986, 0).UTC()},
		{name: "decimal", value: "1420070400.0", expected: time.Unix(1_420_070_400, 0).UTC()},
		{name: "fraction", value: "1420070400.5", expected: time.Unix(1_420_070_400, 500_000_000).UTC()},
		{name: "before the epoch", value: "-86400", expected: time.Unix(-86400, 0).UTC()},
		{name: "empty"},
		{name: "a date", value: "2015-01-01", expectedError: true},
		{name: "not a number", value: "NaN", expectedError: true},
		{name: "infinite", value: "Inf", expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseTimestamp(testCase.value)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("parseTimestamp() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if !got.Equal(testCase.expected) {
				t.Errorf("parseTimestamp() = %v, expected %v", got, testCase.expected)
			}
		})
	}
}

func TestSizes(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		bytes             int64
		expectedGigabytes float64
		expectedDollars   float64
	}{
		{name: "nothing"},
		{name: "a gigabyte", bytes: 1_000_000_000, expectedGigabytes: 1, expectedDollars: 6.25 / 1099.511627776},
		{name: "a tebibyte", bytes: 1 << 40, expectedGigabytes: 1099.511627776, expectedDollars: 6.25},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := Gigabytes(testCase.bytes); got != testCase.expectedGigabytes {
				t.Errorf("Gigabytes() = %v, expected %v", got, testCase.expectedGigabytes)
			}
			if got := Dollars(testCase.bytes); got < testCase.expectedDollars-1e-9 || got > testCase.expectedDollars+1e-9 {
				t.Errorf("Dollars() = %v, expected %v", got, testCase.expectedDollars)
			}
		})
	}

	if got := GigabytesToBytes(150); got != 150_000_000_000 {
		t.Errorf("GigabytesToBytes(150) = %d, expected 150000000000", got)
	}
}

func TestMonthStart(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		now      time.Time
		expected time.Time
	}{
		{
			name:     "mid-month",
			now:      time.Date(2026, time.December, 25, 14, 0, 0, 0, time.UTC),
			expected: time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			// It is still November by Pacific time, so November's queries may still count.
			name:     "the first hours of a month in UTC",
			now:      time.Date(2026, time.December, 1, 3, 0, 0, 0, time.UTC),
			expected: time.Date(2026, time.November, 1, 8, 0, 0, 0, time.UTC),
		},
		{
			name:     "once the month has begun by Pacific time too",
			now:      time.Date(2026, time.December, 1, 8, 0, 0, 0, time.UTC),
			expected: time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:     "another time zone",
			now:      time.Date(2027, time.January, 1, 0, 30, 0, 0, time.FixedZone("CET", 60*60)),
			expected: time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := monthStart(testCase.now); !got.Equal(testCase.expected) {
				t.Errorf("monthStart() = %v, expected %v", got.UTC(), testCase.expected)
			}
		})
	}
}

func TestSearcherBilledThisMonth(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.December, 25, 14, 0, 0, 0, time.UTC)

	testCases := []struct {
		name          string
		jobs          string
		expected      int64
		expectedError bool
	}{
		{
			name: "queries, a cached one and a job that is no query",
			jobs: `{"jobs":[{"id":"a","statistics":{"query":{"totalBytesBilled":"132069195776"}}},` +
				`{"id":"b","statistics":{"query":{"totalBytesBilled":"748953796608"}}},` +
				`{"id":"c","statistics":{"query":{"cacheHit":true}}},{"id":"d","statistics":{}}]}`,
			expected: 881_022_992_384,
		},
		{name: "no jobs", jobs: `{}`},
		{name: "refused", expectedError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeBigQuery{jobs: testCase.jobs}
			searcher := newSearcher(t, fake)

			billedBytes, err := searcher.BilledThisMonth(t.Context(), now)
			if (err != nil) != testCase.expectedError {
				t.Fatalf("BilledThisMonth() error = %v, expected an error: %v", err, testCase.expectedError)
			}
			if billedBytes != testCase.expected {
				t.Errorf("BilledThisMonth() = %d, expected %d", billedBytes, testCase.expected)
			}

			// Everyone's jobs since the month began, and nothing that runs a query.
			if len(fake.jobQueries) != 1 || len(fake.bodies) != 1 {
				t.Fatalf("job listings = %d of %d requests, expected 1 of 1", len(fake.jobQueries), len(fake.bodies))
			}
			query := fake.jobQueries[0]
			if query.Get("allUsers") != "true" || query.Get("minCreationTime") != "1796083200000" {
				t.Errorf("job listing query = %q, expected everyone's jobs since 2026-12-01", query.Encode())
			}
		})
	}

	if _, err := (&Searcher{Project: "test-project"}).BilledThisMonth(t.Context(), now); err == nil {
		t.Error("BilledThisMonth() with no client: no error")
	}
}

func TestFreeAndBilledBytes(t *testing.T) {
	t.Parallel()

	const tebibyte = 1 << 40

	testCases := []struct {
		name           string
		scanBytes      int64
		billedBytes    int64
		expectedFree   int64
		expectedBilled int64
	}{
		{name: "nothing used", scanBytes: 100, expectedFree: tebibyte},
		{name: "fits in what is left", scanBytes: 100, billedBytes: tebibyte - 100, expectedFree: 100},
		{name: "one byte beyond", scanBytes: 101, billedBytes: tebibyte - 100, expectedFree: 100, expectedBilled: 1},
		{name: "allowance used up", scanBytes: 100, billedBytes: tebibyte, expectedBilled: 100},
		{name: "allowance long used up", scanBytes: 100, billedBytes: 5 * tebibyte, expectedBilled: 100},
		{name: "larger than a whole allowance", scanBytes: 3 * tebibyte, expectedFree: tebibyte, expectedBilled: 2 * tebibyte},
		{name: "a negative total", scanBytes: 100, billedBytes: -5, expectedFree: tebibyte},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := FreeBytes(testCase.billedBytes); got != testCase.expectedFree {
				t.Errorf("FreeBytes() = %d, expected %d", got, testCase.expectedFree)
			}
			if got := BilledBytes(testCase.scanBytes, testCase.billedBytes); got != testCase.expectedBilled {
				t.Errorf("BilledBytes() = %d, expected %d", got, testCase.expectedBilled)
			}
		})
	}
}
