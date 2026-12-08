package cmd

import (
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestParseVersionRange(t *testing.T) {
	for in, want := range map[string][][]versionBound{
		">= 1.0.0, < 1.3.1":     {{{">=", "v1.0.0"}, {"<", "v1.3.1"}}},
		"< 1.48.0":              {{{"<", "v1.48.0"}}},
		"<=v0.4.1":              {{{"<=", "v0.4.1"}}},
		">= 1.0.0-RC1, < 1.3.0": {{{">=", "v1.0.0-RC1"}, {"<", "v1.3.0"}}},
		"v0.22.0 - v0.29.2":     {{{">=", "v0.22.0"}, {"<=", "v0.29.2"}}},
		"= 2.1":                 {{{"=", "v2.1"}}},
		// Several intervals in one field.
		">= 2.2.0, < 2.2.10, >= 2.3.0, < 2.3.7": {{{">=", "v2.2.0"}, {"<", "v2.2.10"}}, {{">=", "v2.3.0"}, {"<", "v2.3.7"}}},
		"< 1.6.38, >= 1.7.0, < 1.7.27":          {{{"<", "v1.6.38"}}, {{">=", "v1.7.0"}, {"<", "v1.7.27"}}},
		"= 1.0.0, = 1.0.1":                      {{{"=", "v1.0.0"}}, {{"=", "v1.0.1"}}},
		// An order that is not lower then upper widens the range.
		"< 1.3.1, >= 1.0.0": {{{"<", "v1.3.1"}}, {{">=", "v1.0.0"}}},
		"< 1.2.0, < 1.3.0":  {{{"<", "v1.2.0"}}, {{"<", "v1.3.0"}}},
	} {
		got, ok := parseVersionRange(in)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v %v, want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "all", "1.2.3", "< 1.0.0 || >= 2.0.0", "every release before the fix", "< next"} {
		if got, ok := parseVersionRange(in); ok {
			t.Errorf("%q: expected no range, got %v", in, got)
		}
	}
}

func TestAdvisoryStatus(t *testing.T) {
	for _, tc := range []struct {
		version, vulnerable, patched, want string
	}{
		{"v1.3.0", ">= 1.0.0, < 1.3.1", "1.3.1", advisoryInRange},
		{"v1.3.1", ">= 1.0.0, < 1.3.1", "1.3.1", advisoryOutOfRange},
		{"v0.9.0", ">= 1.0.0, < 1.3.1", "1.3.1", advisoryOutOfRange},
		{"v1.47.0", "< 1.48.0", "", advisoryInRange},
		{"v0.29.2", "v0.22.0 - v0.29.2", "", advisoryInRange},
		{"v0.30.0", "v0.22.0 - v0.29.2", "", advisoryOutOfRange},
		{"v2.3.6", ">= 2.2.0, < 2.2.10, >= 2.3.0, < 2.3.7", "2.2.10, 2.3.7", advisoryInRange},
		{"v2.2.10", ">= 2.2.0, < 2.2.10, >= 2.3.0, < 2.3.7", "2.2.10, 2.3.7", advisoryOutOfRange},
		{"v2.4.0", ">= 2.2.0, < 2.2.10, >= 2.3.0, < 2.3.7", "2.2.10, 2.3.7", advisoryOutOfRange},
		// A release candidate is older than its release.
		{"v1.3.0-rc.1", ">= 1.0.0, < 1.3.0", "1.3.0", advisoryInRange},
		{"v2.0.0+incompatible", "< 2.0.1", "2.0.1", advisoryInRange},
		// The range wins over the patched version when both are readable.
		{"v1.0.2", "< 1.0.0", "1.0.3", advisoryOutOfRange},
		{"v1.0.2", "all", "1.0.3", advisoryBelowPatched},
		{"v1.0.2", "v1.0.1", "v1.0.3", advisoryBelowPatched},
		{"v1.0.3", "", "1.0.3", advisoryOutOfRange},
		{"v1.0.2", "all", "", advisoryUnknown},
		{"v1.0.2", "1.0.2", "1.0.3, 1.1.1", advisoryUnknown},
		// A pseudo-version of a repository without tags has no place in a range.
		{"v0.0.0-20240102150405-abcdef123456", "< 1.2.0", "1.2.0", advisoryUnknown},
		{"v1.2.1-0.20240102150405-abcdef123456", "< 1.2.0", "1.2.0", advisoryOutOfRange},
		{"", "< 1.2.0", "1.2.0", advisoryUnknown},
	} {
		if got := advisoryStatus(tc.version, tc.vulnerable, tc.patched); got != tc.want {
			t.Errorf("%s against %q, patched %q: got %s, want %s", tc.version, tc.vulnerable, tc.patched, got, tc.want)
		}
	}
}

func TestModulesOfPackage(t *testing.T) {
	selected := map[string]goModule{}
	for _, path := range []string{
		"go.opentelemetry.io/otel",
		"go.opentelemetry.io/otel/exporters/otlp/otlptrace",
		"go.etcd.io/etcd/api/v3",
		"go.etcd.io/etcd/client/v3",
		"github.com/go-jose/go-jose/v4",
		"github.com/containerd/containerd/api",
		"github.com/gorilla/websocket",
	} {
		selected[path] = goModule{Path: path}
	}
	repoModules := []goModule{selected["github.com/gorilla/websocket"]}
	etcd := []string{"go.etcd.io/etcd/api/v3", "go.etcd.io/etcd/client/v3"}
	for _, tc := range []struct {
		name  string
		want  []string
		exact bool
	}{
		{"go.opentelemetry.io/otel", []string{"go.opentelemetry.io/otel"}, true},
		// A path below a module: only the longest module above it can hold the package.
		{"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp", []string{"go.opentelemetry.io/otel/exporters/otlp/otlptrace"}, false},
		{"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc", []string{"go.opentelemetry.io/otel"}, false},
		{"go.opentelemetry.io/otelcol", nil, false},
		{"go.opentelemetry.io/contrib/zpages", nil, false},
		// A path above modules.
		{"go.etcd.io/etcd/v3", etcd, false},
		{"go.etcd.io/etcd", etcd, false},
		{"github.com/containerd/containerd", []string{"github.com/containerd/containerd/api"}, false},
		// Another major version is another module.
		{"go.etcd.io/etcd/v2", nil, false},
		{"github.com/go-jose/go-jose/v3", nil, false},
		{"github.com/go-jose/go-jose", nil, false},
		// Not an import path: the modules of the repository.
		{"gorilla/websocket", []string{"github.com/gorilla/websocket"}, false},
		{"wal", []string{"github.com/gorilla/websocket"}, false},
		{"", []string{"github.com/gorilla/websocket"}, false},
	} {
		mods, exact := modulesOfPackage(tc.name, selected, repoModules)
		var got []string
		for _, mod := range mods {
			got = append(got, mod.Path)
		}
		if !reflect.DeepEqual(got, tc.want) || exact != tc.exact {
			t.Errorf("%q: got %v %v, want %v %v", tc.name, got, exact, tc.want, tc.exact)
		}
	}
}

// testVuln builds one entry of an advisory's vulnerabilities as the API
// returns it. Without ecosystem and name the package is null.
func testVuln(ecosystem, name, vulnerable, patched string) string {
	pkg := "null"
	if ecosystem != "" || name != "" {
		pkg = fmt.Sprintf(`{"ecosystem":%q,"name":%q}`, ecosystem, name)
	}
	return fmt.Sprintf(`{"package":%s,"vulnerable_version_range":%q,"patched_versions":%q}`, pkg, vulnerable, patched)
}

func testAdvisory(id, state string, vulns ...string) string {
	return fmt.Sprintf(`{"ghsa_id":%q,"cve_id":null,"html_url":"https://github.com/advisories/%s","summary":"summary of %s","severity":"high","state":%q,"published_at":"2026-12-03T00:00:00Z","vulnerabilities":[%s]}`,
		id, id, id, state, strings.Join(vulns, ","))
}

// fakeGitHub answers by path and query; a path it does not know is not found.
// It records every request it gets.
type fakeGitHub struct {
	t        *testing.T
	answers  map[string]string
	links    map[string]string
	statuses map[string]int
	seen     []string
}

func (f *fakeGitHub) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		f.seen = append(f.seen, key)
		if got := r.Header.Get("Authorization"); got != "Bearer token" {
			f.t.Errorf("%s: Authorization header %q", key, got)
		}
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: r}
		body, ok := f.answers[key]
		if !ok {
			resp.StatusCode = http.StatusNotFound
			body = `{"message":"Not Found"}`
		}
		if status, ok := f.statuses[key]; ok {
			resp.StatusCode = status
		}
		if link, ok := f.links[key]; ok {
			resp.Header.Set("Link", link)
		}
		resp.Body = io.NopCloser(strings.NewReader(body))
		return resp, nil
	})}
}

func (f *fakeGitHub) rest() *githubREST {
	return &githubREST{client: f.client(), token: "token", baseURL: "https://api.github.test"}
}

const (
	firstPage  = "/repos/acme/lib/security-advisories?state=published&per_page=100"
	secondPage = "/repositories/1/security-advisories?state=published&per_page=100&after=cursor"
)

func TestPublishedAdvisoriesFollowsPages(t *testing.T) {
	gh := &fakeGitHub{
		t: t,
		answers: map[string]string{
			firstPage:  "[" + testAdvisory("GHSA-aaaa-aaaa-aaaa", "published", testVuln("go", "example.com/lib", "< 1.0.1", "1.0.1")) + "]",
			secondPage: "[" + testAdvisory("GHSA-bbbb-bbbb-bbbb", "published", testVuln("", "", "all", "")) + "]",
		},
		links: map[string]string{
			firstPage:  `<https://api.github.test` + secondPage + `>; rel="next"`,
			secondPage: `<https://api.github.test` + firstPage + `>; rel="prev"`,
		},
	}
	got, found, err := gh.rest().publishedAdvisories("acme/lib")
	if err != nil || !found {
		t.Fatalf("got found %v, error %v", found, err)
	}
	if len(got) != 2 || got[0].GHSAID != "GHSA-aaaa-aaaa-aaaa" || got[1].GHSAID != "GHSA-bbbb-bbbb-bbbb" {
		t.Fatalf("unexpected advisories: %+v", got)
	}
	if got[0].Vulnerabilities[0].Package.Name != "example.com/lib" || got[1].Vulnerabilities[0].Package != nil {
		t.Fatalf("unexpected packages: %+v", got)
	}
	if want := []string{firstPage, secondPage}; !reflect.DeepEqual(gh.seen, want) {
		t.Fatalf("requests: got %v, want %v", gh.seen, want)
	}
}

func TestPublishedAdvisoriesNotFound(t *testing.T) {
	gh := &fakeGitHub{t: t}
	got, found, err := gh.rest().publishedAdvisories("acme/gone")
	if err != nil || found || got != nil {
		t.Fatalf("got %v, found %v, error %v", got, found, err)
	}
}

func TestPublishedAdvisoriesStopsOnAnythingElse(t *testing.T) {
	const secret = "GHSA-dddd-dddd-dddd"
	for name, gh := range map[string]*fakeGitHub{
		"an advisory that is not published": {answers: map[string]string{
			firstPage: "[" + testAdvisory("GHSA-aaaa-aaaa-aaaa", "published", testVuln("go", "example.com/lib", "< 1.0.1", "1.0.1")) + "," +
				testAdvisory(secret, "draft", testVuln("go", "example.com/lib", "all", "")) + "]",
		}},
		"a next page without the state": {
			answers: map[string]string{firstPage: "[]"},
			links:   map[string]string{firstPage: `<https://api.github.test/repositories/1/security-advisories?per_page=100&after=cursor>; rel="next"`},
		},
		"a rate limit": {
			answers:  map[string]string{firstPage: `{"message":"API rate limit exceeded"}`},
			statuses: map[string]int{firstPage: http.StatusForbidden},
		},
		"a body that is not a list": {answers: map[string]string{firstPage: `{"message":"surprise"}`}},
	} {
		gh.t = t
		got, _, err := gh.rest().publishedAdvisories("acme/lib")
		if err == nil || got != nil {
			t.Errorf("%s: got %v and error %v, want an error and no advisories", name, got, err)
			continue
		}
		// The error can end up in a public log.
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "summary of") {
			t.Errorf("%s: the error names the advisory: %v", name, err)
		}
		if len(gh.seen) != 1 {
			t.Errorf("%s: expected one request, got %v", name, gh.seen)
		}
	}
}

func TestInGlobalDatabase(t *testing.T) {
	gh := &fakeGitHub{
		t:        t,
		answers:  map[string]string{"/advisories/GHSA-aaaa-aaaa-aaaa": `{}`, "/advisories/GHSA-cccc-cccc-cccc": `{"message":"boom"}`},
		statuses: map[string]int{"/advisories/GHSA-cccc-cccc-cccc": http.StatusInternalServerError},
	}
	rest := gh.rest()
	for id, want := range map[string]struct {
		in      bool
		wantErr bool
	}{
		"GHSA-aaaa-aaaa-aaaa": {true, false},
		"GHSA-bbbb-bbbb-bbbb": {false, false},
		"GHSA-cccc-cccc-cccc": {false, true},
	} {
		got, err := rest.inGlobalDatabase(id)
		if got != want.in || (err != nil) != want.wantErr {
			t.Errorf("%s: got %v, error %v", id, got, err)
		}
	}
}

func advisoriesURL(repo string) string {
	return "/repos/" + repo + "/security-advisories?state=published&per_page=100"
}

func TestCollectAdvisories(t *testing.T) {
	gh := &fakeGitHub{t: t, answers: map[string]string{
		advisoriesURL("acme/lib"): "[" + strings.Join([]string{
			// Names two modules by their paths: the worse one decides.
			testAdvisory("GHSA-aaaa-aaaa-aaaa", "published",
				testVuln("go", "example.com/lib", ">= 1.0.0, < 1.3.1", "1.3.1"),
				testVuln("go", "example.com/lib/tool", "< 0.1.0", "0.1.0")),
			// Also in the database.
			testAdvisory("GHSA-bbbb-bbbb-bbbb", "published", testVuln("go", "example.com/lib", "< 1.2.0", "1.2.0")),
			// Names no package and has no readable range.
			testAdvisory("GHSA-cccc-cccc-cccc", "published", testVuln("", "", "all", "")),
			// Names a module that the graph does not have.
			testAdvisory("GHSA-dddd-dddd-dddd", "published", testVuln("go", "example.com/libcontrib/zpages", "< 0.5.0", "0.5.0")),
			// Names a path below a module: a package of it, or a nested module.
			testAdvisory("GHSA-eeee-eeee-eeee", "published", testVuln("go", " example.com/lib/sub", "< 2.0.0", "2.0.0")),
			// Names something that is not an import path, in a range that no module of the repository is in.
			testAdvisory("GHSA-ffff-ffff-ffff", "published", testVuln("", "lib", "< 0.1.0", "0.1.0")),
			// Names a package of another ecosystem.
			testAdvisory("GHSA-gggg-gggg-gggg", "published", testVuln("npm", "lib", "< 9.0.0", "9.0.0")),
		}, ",") + "]",
		advisoriesURL("acme/quiet"):       "[]",
		"/advisories/GHSA-bbbb-bbbb-bbbb": `{}`,
	}}
	githubRepos := map[string][]goModule{
		"acme/gone":  {{Path: "example.com/gone", Version: "v1.0.0"}},
		"acme/lib":   {{Path: "example.com/lib/tool", Version: "v0.2.0"}, {Path: "example.com/lib", Version: "v1.3.0"}},
		"acme/quiet": {{Path: "example.com/quiet", Version: "v1.0.0"}},
	}

	got, warnings, err := collectAdvisories(gh.rest(), githubRepos, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"repository acme/gone not found"}; !reflect.DeepEqual(warnings, want) {
		t.Errorf("warnings: got %v, want %v", warnings, want)
	}
	type row struct{ id, status string }
	rows := func(advisories []RepoAdvisory) []row {
		var out []row
		for _, a := range advisories {
			out = append(out, row{a.GHSAID, a.Status})
		}
		return out
	}
	want := []row{
		{"GHSA-aaaa-aaaa-aaaa", advisoryInRange},
		{"GHSA-cccc-cccc-cccc", advisoryUnknown},
		{"GHSA-eeee-eeee-eeee", advisoryUnknown},
		{"GHSA-ffff-ffff-ffff", advisoryOutOfRange},
		{"GHSA-dddd-dddd-dddd", advisoryNotADependency},
		{"GHSA-gggg-gggg-gggg", advisoryNotADependency},
	}
	if !reflect.DeepEqual(rows(got), want) {
		t.Fatalf("got %v, want %v", rows(got), want)
	}
	for i, wantFindings := range [][]AdvisoryFinding{
		{
			{"example.com/lib", "example.com/lib", "v1.3.0", ">= 1.0.0, < 1.3.1", "1.3.1", advisoryInRange},
			{"example.com/lib/tool", "example.com/lib/tool", "v0.2.0", "< 0.1.0", "0.1.0", advisoryOutOfRange},
		},
		{
			{"", "example.com/lib", "v1.3.0", "all", "", advisoryUnknown},
			{"", "example.com/lib/tool", "v0.2.0", "all", "", advisoryUnknown},
		},
		// In the range by its number, but the name is not the module's path.
		{{"example.com/lib/sub", "example.com/lib", "v1.3.0", "< 2.0.0", "2.0.0", advisoryUnknown}},
		{
			{"lib", "example.com/lib", "v1.3.0", "< 0.1.0", "0.1.0", advisoryOutOfRange},
			{"lib", "example.com/lib/tool", "v0.2.0", "< 0.1.0", "0.1.0", advisoryOutOfRange},
		},
		{},
		{},
	} {
		if !reflect.DeepEqual(got[i].Findings, wantFindings) {
			t.Errorf("%s: got findings %+v, want %+v", got[i].GHSAID, got[i].Findings, wantFindings)
		}
	}
	if got[0].Repo != "acme/lib" || got[0].InGlobalDatabase || got[0].Severity != "high" || got[0].URL == "" {
		t.Errorf("unexpected advisory: %+v", got[0])
	}
	if want := []string{"lib"}; !reflect.DeepEqual(got[5].Packages, want) {
		t.Errorf("%s: got packages %v, want %v", got[5].GHSAID, got[5].Packages, want)
	}

	all, _, err := collectAdvisories(gh.rest(), githubRepos, true)
	if err != nil {
		t.Fatal(err)
	}
	wantAll := append(append(append([]row{}, want[:3]...), row{"GHSA-bbbb-bbbb-bbbb", advisoryOutOfRange}), want[3:]...)
	if !reflect.DeepEqual(rows(all), wantAll) {
		t.Fatalf("with all: got %v, want %v", rows(all), wantAll)
	}
	if !all[3].InGlobalDatabase {
		t.Errorf("expected %s to be in the database", all[3].GHSAID)
	}

	text := captureStdout(t, func() { outputAdvisoriesText(AdvisoriesResult{Advisories: got, Warnings: warnings}, false) })
	for _, line := range []string{
		"NOT IN THE GITHUB ADVISORY DATABASE (6):",
		"GHSA-aaaa-aaaa-aaaa in-range acme/lib (high)",
		`in-range <- example.com/lib v1.3.0 (vulnerable: ">= 1.0.0, < 1.3.1", patched: "1.3.1")`,
		`unknown <- example.com/lib v1.3.0, named "example.com/lib/sub" (vulnerable: "< 2.0.0", patched: "2.0.0")`,
		"repository acme/gone not found",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("text output lacks %q:\n%s", line, text)
		}
	}
}

func TestCollectAdvisoriesStopsOnAnAdvisoryThatIsNotPublished(t *testing.T) {
	gh := &fakeGitHub{t: t, answers: map[string]string{
		advisoriesURL("acme/a"): "[" + testAdvisory("GHSA-aaaa-aaaa-aaaa", "published", testVuln("go", "example.com/a", "< 1.0.1", "1.0.1")) + "]",
		advisoriesURL("acme/b"): "[" + testAdvisory("GHSA-dddd-dddd-dddd", "triage", testVuln("go", "example.com/b", "all", "")) + "]",
	}}
	githubRepos := map[string][]goModule{
		"acme/a": {{Path: "example.com/a", Version: "v1.0.0"}},
		"acme/b": {{Path: "example.com/b", Version: "v1.0.0"}},
	}
	got, warnings, err := collectAdvisories(gh.rest(), githubRepos, false)
	if err == nil || got != nil || warnings != nil {
		t.Fatalf("got %v, warnings %v, error %v: want an error and nothing else", got, warnings, err)
	}
}

func TestAdvisoriesRefusesVanityConcurrencyBelowOne(t *testing.T) {
	orig := vanityConcurrency
	defer func() { vanityConcurrency = orig }()

	for _, n := range []int{0, -1} {
		vanityConcurrency = n
		err := runAdvisories(advisoriesCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "--vanity-concurrency must be at least 1") {
			t.Errorf("%d: expected an error about --vanity-concurrency, got %v", n, err)
		}
	}
}
