/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// Statuses of an advisory against the module graph, most pressing first.
const (
	advisoryInRange        = "in-range"         // the selected version of the named module is inside the declared range
	advisoryBelowPatched   = "below-patched"    // no readable range; the selected version is below the patched one
	advisoryUnknown        = "unknown"          // the name is not a module path but may mean a module, or nothing to compare is readable
	advisoryOutOfRange     = "out-of-range"     // the selected version is outside the range, or not below the patched one
	advisoryNotADependency = "not-a-dependency" // the advisory names modules that the graph does not have
)

var advisoryStatusRank = map[string]int{
	advisoryInRange:        0,
	advisoryBelowPatched:   1,
	advisoryUnknown:        2,
	advisoryOutOfRange:     3,
	advisoryNotADependency: 4,
}

// AdvisoryFinding is one package of an advisory compared with a module of the
// graph. Package is the name as the advisory has it.
type AdvisoryFinding struct {
	Package         string `json:"package"`
	Module          string `json:"module"`
	Version         string `json:"version"`
	VulnerableRange string `json:"vulnerableRange"`
	PatchedVersions string `json:"patchedVersions"`
	Status          string `json:"status"`
}

// RepoAdvisory is a published security advisory of a dependency's repository.
type RepoAdvisory struct {
	GHSAID           string            `json:"ghsaId"`
	CVEID            string            `json:"cveId,omitempty"`
	Repo             string            `json:"repo"`
	URL              string            `json:"url"`
	Severity         string            `json:"severity,omitempty"`
	Summary          string            `json:"summary"`
	PublishedAt      string            `json:"publishedAt"`
	InGlobalDatabase bool              `json:"inGlobalDatabase"`
	Status           string            `json:"status"`
	Packages         []string          `json:"packages"`
	Findings         []AdvisoryFinding `json:"findings"`
}

// AdvisoriesResult holds the complete result of the advisories check.
type AdvisoriesResult struct {
	Advisories []RepoAdvisory `json:"advisories"`
	Unresolved []string       `json:"unresolved,omitempty"`
	Warnings   []string       `json:"warnings,omitempty"`
}

// ghAdvisory is a repository security advisory as the GitHub REST API returns it.
type ghAdvisory struct {
	GHSAID          string `json:"ghsa_id"`
	CVEID           string `json:"cve_id"`
	HTMLURL         string `json:"html_url"`
	Summary         string `json:"summary"`
	Severity        string `json:"severity"`
	State           string `json:"state"`
	PublishedAt     string `json:"published_at"`
	Vulnerabilities []struct {
		Package *struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
		} `json:"package"`
		VulnerableVersionRange string `json:"vulnerable_version_range"`
		PatchedVersions        string `json:"patched_versions"`
	} `json:"vulnerabilities"`
}

// githubREST reads the GitHub REST API, one request at a time.
type githubREST struct {
	client  *http.Client
	token   string
	baseURL string
}

var advisoriesAll bool

var advisoriesCmd = &cobra.Command{
	Use:   "advisories",
	Short: "List published security advisories of dependency repositories that are not in the GitHub Advisory Database",
	Long: `Reads the published security advisories of the GitHub repository of every
dependency (direct and transitive) and lists the ones that the GitHub Advisory
Database does not have. A maintainer can publish an advisory on a repository
that never reaches that database, and scanners that read the database, or one
fed from it, do not show it.

Each advisory is compared with the version the module graph selects:

  in-range          the version of the named module is inside the declared vulnerable range
  below-patched     the range is not readable; the version is below the patched version
  unknown           read it: the name is not a module path but may mean a module of the
                    graph, or neither the range nor the patched version is readable
  out-of-range      the version is outside the range, or not below the patched version
  not-a-dependency  the advisory names modules that the graph does not have

The package name and the range of an advisory are free text. Only a name that
is the path of a module can be in-range or below-patched. A status says what
the advisory declares, not whether the code is reached.

Only published advisories are requested. If GitHub returns an advisory in any
other state, which a token with security access to that repository can see,
the command stops and prints nothing. Use a token without such access.

Requires a GitHub token via --github-token-path or the GITHUB_TOKEN environment variable.`,
	RunE: runAdvisories,
}

func runAdvisories(cmd *cobra.Command, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("advisories does not take any arguments")
	}
	if vanityConcurrency < 1 {
		return fmt.Errorf("--vanity-concurrency must be at least 1, got %d", vanityConcurrency)
	}

	token, err := resolveGitHubToken()
	if err != nil {
		return err
	}

	modules, err := listAllModules(mainModules)
	if err != nil {
		return fmt.Errorf("listing modules: %w", err)
	}
	githubRepos, unresolved := resolveModuleRepos(modules)

	fmt.Fprintf(os.Stderr, "\nReading the published advisories of %d unique GitHub repos...\n", len(githubRepos))
	gh := &githubREST{client: &http.Client{Timeout: 30 * time.Second}, token: token, baseURL: "https://api.github.com"}
	advisories, warnings, err := collectAdvisories(gh, githubRepos, advisoriesAll)
	if err != nil {
		return err
	}

	result := AdvisoriesResult{Advisories: advisories, Unresolved: unresolved, Warnings: warnings}
	if jsonOutput {
		outputRaw, err := json.MarshalIndent(result, "", "\t")
		if err != nil {
			return err
		}
		fmt.Println(string(outputRaw))
		return nil
	}
	outputAdvisoriesText(result, advisoriesAll)
	return nil
}

// collectAdvisories reads the published advisories of every repo and compares
// them with the modules. Without all it keeps only the advisories that the
// GitHub Advisory Database does not have.
func collectAdvisories(gh *githubREST, githubRepos map[string][]goModule, all bool) ([]RepoAdvisory, []string, error) {
	selected := make(map[string]goModule)
	repos := make([]string, 0, len(githubRepos))
	for repo, mods := range githubRepos {
		repos = append(repos, repo)
		for _, mod := range mods {
			selected[mod.Path] = mod
		}
	}
	sort.Strings(repos)

	advisories := []RepoAdvisory{}
	var warnings []string
	for _, repo := range repos {
		listed, found, err := gh.publishedAdvisories(repo)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			warnings = append(warnings, fmt.Sprintf("repository %s not found", repo))
			continue
		}
		for _, a := range listed {
			inGlobal, err := gh.inGlobalDatabase(a.GHSAID)
			if err != nil {
				return nil, nil, err
			}
			if inGlobal && !all {
				continue
			}
			advisories = append(advisories, compareAdvisory(repo, a, inGlobal, selected, githubRepos[repo]))
		}
	}
	sort.SliceStable(advisories, func(i, j int) bool {
		if ri, rj := advisoryStatusRank[advisories[i].Status], advisoryStatusRank[advisories[j].Status]; ri != rj {
			return ri < rj
		}
		if advisories[i].Repo != advisories[j].Repo {
			return advisories[i].Repo < advisories[j].Repo
		}
		return advisories[i].GHSAID < advisories[j].GHSAID
	})
	return advisories, warnings, nil
}

// compareAdvisory compares every package of an advisory with the modules it can mean.
func compareAdvisory(repo string, a ghAdvisory, inGlobal bool, selected map[string]goModule, repoModules []goModule) RepoAdvisory {
	out := RepoAdvisory{
		GHSAID:           a.GHSAID,
		CVEID:            a.CVEID,
		Repo:             repo,
		URL:              a.HTMLURL,
		Severity:         a.Severity,
		Summary:          a.Summary,
		PublishedAt:      a.PublishedAt,
		InGlobalDatabase: inGlobal,
		Status:           advisoryNotADependency,
		Packages:         []string{},
		Findings:         []AdvisoryFinding{},
	}
	for _, v := range a.Vulnerabilities {
		name := ""
		if v.Package != nil {
			name = strings.TrimSpace(v.Package.Name)
			if name != "" {
				out.Packages = append(out.Packages, name)
			}
			// A package of another ecosystem in the same repository is not a module.
			if eco := v.Package.Ecosystem; eco != "" && eco != "go" && eco != "other" {
				continue
			}
		}
		mods, exact := modulesOfPackage(name, selected, repoModules)
		for _, mod := range mods {
			status := advisoryStatus(mod.Version, v.VulnerableVersionRange, v.PatchedVersions)
			// A name that is not the path of the module can mean a package of it
			// or a module that the graph does not have: someone has to read it.
			if !exact && advisoryStatusRank[status] < advisoryStatusRank[advisoryUnknown] {
				status = advisoryUnknown
			}
			out.Findings = append(out.Findings, AdvisoryFinding{
				Package:         name,
				Module:          mod.Path,
				Version:         mod.Version,
				VulnerableRange: v.VulnerableVersionRange,
				PatchedVersions: v.PatchedVersions,
				Status:          status,
			})
			if advisoryStatusRank[status] < advisoryStatusRank[out.Status] {
				out.Status = status
			}
		}
	}
	// Nothing to compare.
	if len(a.Vulnerabilities) == 0 {
		out.Status = advisoryUnknown
	}
	return out
}

var majorSuffixRe = regexp.MustCompile(`/v[0-9]+$`)

// splitMajor splits a module path into the path without its major version
// suffix and the suffix ("v3", or "" when there is none).
func splitMajor(path string) (string, string) {
	if loc := majorSuffixRe.FindStringIndex(path); loc != nil {
		return path[:loc[0]], path[loc[0]+1:]
	}
	return path, ""
}

func pathBelow(path, parent string) bool {
	return strings.HasPrefix(path, parent+"/")
}

// modulesOfPackage returns the modules that the package name of an advisory
// can mean, and whether the name is the path of the module. The name is free
// text: advisories have "go.etcd.io/etcd/v3" for the modules below
// go.etcd.io/etcd, a package path, "wal", "owner/repo" and nothing at all.
func modulesOfPackage(name string, selected map[string]goModule, repoModules []goModule) ([]goModule, bool) {
	if mod, ok := selected[name]; ok {
		return []goModule{mod}, true
	}
	var related []goModule
	if first, _, _ := strings.Cut(name, "/"); !strings.Contains(first, ".") {
		// Not an import path: any module of the repository.
		related = append(related, repoModules...)
	} else {
		nameBase, nameMajor := splitMajor(name)
		var parent goModule
		for _, mod := range selected {
			modBase, modMajor := splitMajor(mod.Path)
			if nameMajor != "" && modMajor != "" && nameMajor != modMajor {
				continue
			}
			switch {
			case pathBelow(modBase, nameBase):
				related = append(related, mod)
			case pathBelow(nameBase, modBase) && len(mod.Path) > len(parent.Path):
				// A package belongs to the module with the longest path above it.
				parent = mod
			}
		}
		if parent.Path != "" {
			related = append(related, parent)
		}
	}
	sort.Slice(related, func(i, j int) bool { return related[i].Path < related[j].Path })
	return related, false
}

type versionBound struct {
	op      string
	version string
}

var versionBoundRe = regexp.MustCompile(`^(>=|<=|>|<|=)\s*(\S+)$`)
var versionSpanRe = regexp.MustCompile(`^(\S+)\s+-\s+(\S+)$`)

// advisoryVersion returns a version of an advisory in the form module versions
// have, and whether it is one.
func advisoryVersion(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "v") {
		s = "v" + s
	}
	_, ok := parseSemverLike(s)
	return s, ok
}

// parseVersionRange reads a declared range such as ">= 1.0.0, < 1.3.1",
// ">= 2.2.0, < 2.2.10, >= 2.3.0, < 2.3.7" or "v0.22.0 - v0.29.2" as a list of
// intervals. The field is free text: anything else is not a range.
func parseVersionRange(s string) ([][]versionBound, bool) {
	s = strings.TrimSpace(s)
	if m := versionSpanRe.FindStringSubmatch(s); m != nil {
		low, okLow := advisoryVersion(m[1])
		high, okHigh := advisoryVersion(m[2])
		return [][]versionBound{{{">=", low}, {"<=", high}}}, okLow && okHigh
	}
	var intervals [][]versionBound
	var current []versionBound
	closed := false
	for _, term := range strings.Split(s, ",") {
		m := versionBoundRe.FindStringSubmatch(strings.TrimSpace(term))
		if m == nil {
			return nil, false
		}
		version, ok := advisoryVersion(m[2])
		if !ok {
			return nil, false
		}
		upper := strings.HasPrefix(m[1], "<")
		// An interval is a lower bound, an upper bound or both, in that order.
		// Any other term starts the next one, so that a doubt widens the range.
		if len(current) > 0 && (!upper || closed) {
			intervals = append(intervals, current)
			current = nil
		}
		current = append(current, versionBound{m[1], version})
		closed = upper || m[1] == "="
	}
	return append(intervals, current), true
}

// withinRange reports whether the version is inside one of the intervals.
func withinRange(version string, intervals [][]versionBound) bool {
	for _, bounds := range intervals {
		if withinBounds(version, bounds) {
			return true
		}
	}
	return false
}

func withinBounds(version string, bounds []versionBound) bool {
	for _, b := range bounds {
		cmp, _ := compareSemverLike(version, b.version)
		switch b.op {
		case ">=":
			if cmp < 0 {
				return false
			}
		case "<=":
			if cmp > 0 {
				return false
			}
		case ">":
			if cmp <= 0 {
				return false
			}
		case "<":
			if cmp >= 0 {
				return false
			}
		case "=":
			if cmp != 0 {
				return false
			}
		}
	}
	return true
}

// advisoryStatus compares a selected module version with the range and the
// patched version an advisory declares.
func advisoryStatus(version, vulnerableRange, patchedVersions string) string {
	core, ok := parseSemverLike(version)
	// A pseudo-version of a repository without tags has no place in a range.
	if !ok || (core == [3]int{} && prerelease(version) != "") {
		return advisoryUnknown
	}
	if intervals, ok := parseVersionRange(vulnerableRange); ok {
		if withinRange(version, intervals) {
			return advisoryInRange
		}
		return advisoryOutOfRange
	}
	if patched, ok := advisoryVersion(patchedVersions); ok {
		if cmp, _ := compareSemverLike(version, patched); cmp < 0 {
			return advisoryBelowPatched
		}
		return advisoryOutOfRange
	}
	return advisoryUnknown
}

func (g *githubREST) get(url string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "depstat")
	return g.client.Do(req)
}

func githubStatusError(resp *http.Response, url string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("GitHub API returned status %d for %s: %s", resp.StatusCode, url, strings.TrimSpace(string(body)))
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// publishedAdvisories returns the published security advisories of a
// repository, and false when GitHub does not know the repository.
func (g *githubREST) publishedAdvisories(repo string) ([]ghAdvisory, bool, error) {
	var all []ghAdvisory
	url := g.baseURL + "/repos/" + repo + "/security-advisories?state=published&per_page=100"
	for url != "" {
		if !strings.Contains(url, "state=published") {
			return nil, false, fmt.Errorf("the next page of advisories of %s does not ask for published advisories only", repo)
		}
		page, next, found, err := g.advisoriesPage(repo, url)
		if err != nil || !found {
			return nil, false, err
		}
		for _, a := range page {
			// The output may be public: never name an advisory that is not.
			if a.State != "published" {
				return nil, false, fmt.Errorf("GitHub returned an advisory of %s that is not published; "+
					"nothing is printed. Use a token without security access to that repository", repo)
			}
		}
		all = append(all, page...)
		url = next
	}
	return all, true, nil
}

// advisoriesPage reads one page of advisories and returns the URL of the next one.
func (g *githubREST) advisoriesPage(repo, url string) (page []ghAdvisory, next string, found bool, err error) {
	resp, err := g.get(url)
	if err != nil {
		return nil, "", false, fmt.Errorf("reading the advisories of %s: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, githubStatusError(resp, url)
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, "", false, fmt.Errorf("parsing the advisories of %s: %w", repo, err)
	}
	if m := linkNextRe.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
		next = m[1]
	}
	return page, next, true, nil
}

// inGlobalDatabase reports whether the GitHub Advisory Database has the advisory.
func (g *githubREST) inGlobalDatabase(ghsaID string) (bool, error) {
	url := g.baseURL + "/advisories/" + ghsaID
	resp, err := g.get(url)
	if err != nil {
		return false, fmt.Errorf("looking up %s in the GitHub Advisory Database: %w", ghsaID, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, githubStatusError(resp, url)
}

func outputAdvisoriesText(result AdvisoriesResult, all bool) {
	fmt.Println()
	what := "PUBLISHED REPOSITORY ADVISORIES NOT IN THE GITHUB ADVISORY DATABASE"
	if all {
		what = "PUBLISHED REPOSITORY ADVISORIES"
	}
	if len(result.Advisories) == 0 {
		fmt.Printf("NO %s.\n", what)
	} else {
		fmt.Printf("%s (%d):\n", what, len(result.Advisories))
	}
	for _, a := range result.Advisories {
		fmt.Printf("  %s %s %s", a.GHSAID, a.Status, a.Repo)
		if a.Severity != "" {
			fmt.Printf(" (%s)", a.Severity)
		}
		if all && a.InGlobalDatabase {
			fmt.Print(" [in the database]")
		}
		fmt.Printf("\n    %s\n    %s\n", a.Summary, a.URL)
		for _, f := range a.Findings {
			named := ""
			if f.Package != f.Module {
				named = fmt.Sprintf(", named %q", f.Package)
			}
			fmt.Printf("    %s <- %s %s%s (vulnerable: %q, patched: %q)\n", f.Status, f.Module, f.Version, named, f.VulnerableRange, f.PatchedVersions)
		}
	}
	if len(result.Warnings) > 0 {
		fmt.Printf("\nWARNINGS (%d):\n", len(result.Warnings))
		for _, w := range result.Warnings {
			fmt.Printf("  - %s\n", w)
		}
	}
}

func init() {
	rootCmd.AddCommand(advisoriesCmd)
	advisoriesCmd.Flags().StringVarP(&dir, "dir", "d", "", "Directory containing the module to evaluate. Defaults to the current directory.")
	advisoriesCmd.Flags().BoolVarP(&jsonOutput, "json", "j", false, "Get the output in JSON format")
	advisoriesCmd.Flags().StringSliceVarP(&mainModules, "mainModules", "m", []string{}, "Specify main modules")
	advisoriesCmd.Flags().StringVar(&githubTokenPath, "github-token-path", "", "Path to a file containing the GitHub API token. If not set, uses GITHUB_TOKEN env var.")
	advisoriesCmd.Flags().BoolVar(&advisoriesAll, "all", false, "Also list the advisories that the GitHub Advisory Database has")
	advisoriesCmd.Flags().IntVar(&vanityConcurrency, "vanity-concurrency", 20, "Number of vanity import paths resolved at the same time")
}
