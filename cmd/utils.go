/*
Copyright 2021 The Kubernetes Authors.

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
	"bufio"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func printChain(slice []string) {
	fmt.Println()
	fmt.Println(strings.Join(slice, " -> "))
}

// DependencyOverview holds dependency module informations
type DependencyOverview struct {
	// Dependency graph edges modelled as node plus adjacency nodes
	Graph map[string][]string
	// List of all direct dependencies
	DirectDepList []string
	// List of all transitive dependencies
	TransDepList []string
	// Name of the module from which the dependencies are computed
	MainModules []string
	// Versions maps module name to its effective version in the graph
	Versions map[string]string
}

// getMainModule returns the main module name using "go list -m"
func getMainModule() string {
	goListM := exec.Command("go", "list", "-m")
	if dir != "" {
		goListM.Dir = dir
	}
	output, err := goListM.Output()
	if err != nil {
		return ""
	}
	// In workspaces, "go list -m" returns multiple modules, one per line.
	// The first line is the main module of the current directory.
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0])
	}
	return ""
}

func getDepInfo(mainModules []string) *DependencyOverview {
	if len(mainModules) == 0 {
		mainModules = autoDetectMainModules()
	}

	// get output of "go mod graph" in a string
	goModGraph := exec.Command("go", "mod", "graph")
	if dir != "" {
		goModGraph.Dir = dir
	}
	goModGraphOutput, err := goModGraph.Output()
	if err != nil {
		log.Fatal(err)
	}
	goModGraphOutputString := string(goModGraphOutput)

	// create a graph of dependencies from that output
	depGraph := generateGraph(goModGraphOutputString, mainModules)
	depGraph = applyModuleExclusions(depGraph, excludeModules)
	return &depGraph
}

func autoDetectMainModules() []string {
	if !autoMainModules {
		if mainMod := getMainModule(); mainMod != "" {
			return []string{mainMod}
		}
		return nil
	}

	baseDir := dir
	if baseDir == "" {
		wd, err := os.Getwd()
		if err == nil {
			baseDir = wd
		}
	}

	modules, err := detectModulesFromGoWork(baseDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to parse go.work: %v\n", err)
	}
	if len(modules) == 0 {
		modules, err = detectModulesByScan(baseDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to scan modules: %v\n", err)
		}
	}
	if len(modules) == 0 {
		if mainMod := getMainModule(); mainMod != "" {
			return []string{mainMod}
		}
		return nil
	}

	filtered := filterDefaultModuleExclusions(modules)
	printAutoModuleSelection(filtered, modules)
	return filtered
}

func detectModulesFromGoWork(baseDir string) ([]string, error) {
	path := filepath.Join(baseDir, "go.work")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	lines := strings.Split(string(data), "\n")
	var modules []string
	var inUse bool
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "use (") {
			inUse = true
			continue
		}
		if inUse && trim == ")" {
			inUse = false
			continue
		}
		if strings.HasPrefix(trim, "use ") {
			trim = strings.TrimSpace(strings.TrimPrefix(trim, "use "))
		}
		if strings.HasPrefix(trim, "//") || strings.HasPrefix(trim, "#") || trim == "" {
			continue
		}
		if inUse || strings.HasPrefix(line, "use ") {
			path := trim
			if !filepath.IsAbs(path) {
				path = filepath.Join(baseDir, path)
			}
			modPath, err := modulePathFromDir(path)
			if err != nil {
				return nil, err
			}
			modules = append(modules, modPath)
		}
	}
	return uniqueStrings(modules), nil
}

func detectModulesByScan(baseDir string) ([]string, error) {
	var modules []string
	walkFn := func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "go.mod" {
			return nil
		}
		modDir := filepath.Dir(path)
		if autoMainModulesDepth > 0 {
			rel, err := filepath.Rel(baseDir, modDir)
			if err == nil {
				depth := len(strings.Split(rel, string(filepath.Separator)))
				if rel == "." {
					depth = 0
				}
				if depth > autoMainModulesDepth {
					return nil
				}
			}
		}
		modPath, err := modulePathFromDir(modDir)
		if err != nil {
			return err
		}
		modules = append(modules, modPath)
		return nil
	}
	if err := filepath.WalkDir(baseDir, walkFn); err != nil {
		return nil, err
	}
	return uniqueStrings(modules), nil
}

func modulePathFromDir(dir string) (string, error) {
	file := filepath.Join(dir, "go.mod")
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module ")), nil
		}
	}
	return "", fmt.Errorf("module path not found in %s", file)
}

func filterDefaultModuleExclusions(mods []string) []string {
	filtered := make([]string, 0, len(mods))
	for _, mod := range mods {
		if strings.Contains(mod, "/tools/") || strings.HasSuffix(mod, "/tools") {
			continue
		}
		filtered = append(filtered, mod)
	}
	return filtered
}

func printAutoModuleSelection(selected []string, discovered []string) {
	if len(selected) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "Auto-detected %d modules (excluding tools/*):\n", len(selected))
	for _, mod := range selected {
		fmt.Fprintf(os.Stderr, "  - %s\n", mod)
	}
	if len(discovered) != len(selected) {
		fmt.Fprintln(os.Stderr, "Use --mainModules to override.")
	}
}

func uniqueStrings(items []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, item := range items {
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func printDeps(deps []string) {
	fmt.Println()
	sort.Strings(deps)
	for _, dep := range deps {
		fmt.Println(dep)
	}
	fmt.Println()
}

// we need this since a dependency can be both a direct and an indirect dependency
func getAllDeps(directDeps []string, transDeps []string) []string {
	var allDeps []string
	for _, dep := range directDeps {
		if !contains(allDeps, dep) {
			allDeps = append(allDeps, dep)
		}
	}
	for _, dep := range transDeps {
		if !contains(allDeps, dep) {
			allDeps = append(allDeps, dep)
		}
	}
	return allDeps
}

func contains(s []string, str string) bool {
	for _, v := range s {
		if v == str {
			return true
		}
	}
	return false
}

// compares two slices of strings
func isSliceSame(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for iterator := 0; iterator < len(a); iterator++ {
		if a[iterator] != b[iterator] {
			return false
		}
	}
	return true
}

func sliceContains(val []Chain, key Chain) bool {
	for _, v := range val {
		if isSliceSame(v, key) {
			return true
		}
	}
	return false
}

type module struct {
	name    string
	version string
}

func parseModule(s string) module {
	if strings.Contains(s, "@") {
		parts := strings.SplitN(s, "@", 2)
		return module{name: parts[0], version: parts[1]}
	}
	return module{name: s}
}

// classifyTestDeps runs `go mod why -m` in batch mode and returns
// a set of module names that are only reachable through test imports.
// A module is test-only if the shortest import path from the main module
// passes through a .test pseudo-package (generated by `go test`).
func classifyTestDeps(deps []string) (map[string]bool, error) {
	testOnly, _, err := classifyDeps(deps)
	return testOnly, err
}

// classifyDeps is classifyTestDeps that also returns the set of modules
// that no package of the main module needs.
func classifyDeps(deps []string) (testOnly, notNeeded map[string]bool, err error) {
	if len(deps) == 0 {
		return map[string]bool{}, map[string]bool{}, nil
	}
	args := append([]string{"mod", "why", "-m"}, deps...)
	cmd := exec.Command("go", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("go mod why -m failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	testOnly, notNeeded = parseModWhyOutput(string(output))
	return testOnly, notNeeded, nil
}

// parseModWhyOutput parses `go mod why -m` batch output and returns
// modules that are test-only (all import paths go through .test packages)
// and modules that the main module does not need.
//
// The output format is one stanza per module, separated by blank lines:
//
//	# module/name
//	package/path
//	package/path.test
//	target/package
//
// A module is test-only if any line in its stanza ends with ".test".
// A stanza containing "(main module does not need ...)" is a module that is
// in the graph but that no package needs; it is not test-only.
func parseModWhyOutput(output string) (testOnly, notNeeded map[string]bool) {
	testOnly = make(map[string]bool)
	notNeeded = make(map[string]bool)
	scanner := bufio.NewScanner(strings.NewReader(output))

	var currentModule string
	var hasTestPath bool

	for scanner.Scan() {
		line := scanner.Text()

		if strings.HasPrefix(line, "# ") {
			// New stanza — save previous module result
			if currentModule != "" && hasTestPath {
				testOnly[currentModule] = true
			}
			currentModule = strings.TrimPrefix(line, "# ")
			hasTestPath = false
			continue
		}

		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "(main module does not need") {
			if currentModule != "" {
				notNeeded[currentModule] = true
			}
			currentModule = ""
			continue
		}

		if strings.HasSuffix(line, ".test") {
			hasTestPath = true
		}
	}

	// Handle last stanza
	if currentModule != "" && hasTestPath {
		testOnly[currentModule] = true
	}

	return testOnly, notNeeded
}

// VendorModule represents a module entry from vendor/modules.txt.
type VendorModule struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

// gitShowFile reads a file from a specific git ref.
// Returns content and true if found, empty string and false if not.
func gitShowFile(ref, filePath string) (string, bool) {
	cmd := exec.Command("git", "show", ref+":"+filePath)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

// parseVendorModulesTxt parses vendor/modules.txt content and returns vendored modules.
// Lines starting with "# <path> <version>" are module entries.
// Replacement lines ("# module => replacement") are skipped.
func parseVendorModulesTxt(content string) []VendorModule {
	var modules []VendorModule
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "# ") {
			continue
		}
		fields := strings.Fields(line[2:])
		if len(fields) < 2 {
			continue
		}
		// Skip replacement lines ("# module => replacement")
		if len(fields) >= 3 && fields[1] == "=>" {
			continue
		}
		modules = append(modules, VendorModule{Path: fields[0], Version: fields[1]})
	}
	return modules
}

// gitDiffFiles returns added/deleted files between two refs under a given path prefix.
func gitDiffFiles(baseRef, headRef, pathPrefix string) (added []string, deleted []string, err error) {
	addCmd := exec.Command("git", "diff", "--diff-filter=A", "--name-only", baseRef, headRef, "--", pathPrefix)
	if dir != "" {
		addCmd.Dir = dir
	}
	addOut, err := addCmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("git diff --diff-filter=A: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(addOut)), "\n") {
		if line != "" {
			added = append(added, line)
		}
	}

	delCmd := exec.Command("git", "diff", "--diff-filter=D", "--name-only", baseRef, headRef, "--", pathPrefix)
	if dir != "" {
		delCmd.Dir = dir
	}
	delOut, err := delCmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("git diff --diff-filter=D: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(delOut)), "\n") {
		if line != "" {
			deleted = append(deleted, line)
		}
	}

	return added, deleted, nil
}

func generateGraph(goModGraphOutputString string, mainModules []string) DependencyOverview {
	depGraph := DependencyOverview{MainModules: mainModules}
	versionedGraph := make(map[module][]module)
	var lhss []module
	graph := make(map[string][]string)
	scanner := bufio.NewScanner(strings.NewReader(goModGraphOutputString))

	var versionedMainModules []module
	var seenVersionedMainModules = map[module]bool{}
	for scanner.Scan() {
		line := scanner.Text()
		words := strings.Fields(line)
		if len(words) < 2 {
			continue
		}

		lhs := parseModule(words[0])
		// Skip go toolchain lines (e.g., "go@1.21.0 toolchain@go1.21.0")
		// These are not real modules and should not be treated as main modules
		if lhs.name == "go" || strings.HasPrefix(lhs.name, "toolchain") {
			continue
		}
		if len(versionedMainModules) == 0 || contains(mainModules, lhs.name) {
			if !seenVersionedMainModules[lhs] {
				// remember our root module and listed main modules
				versionedMainModules = append(versionedMainModules, lhs)
				seenVersionedMainModules[lhs] = true
			}
		}
		if len(depGraph.MainModules) == 0 {
			// record the first module we see as the main module by default
			depGraph.MainModules = append(depGraph.MainModules, lhs.name)
		}
		rhs := parseModule(words[1])
		// A required go or toolchain version is not a dependency either.
		if rhs.name == "go" || strings.HasPrefix(rhs.name, "toolchain") {
			continue
		}

		// remember the order we observed lhs modules in
		if len(versionedGraph[lhs]) == 0 {
			lhss = append(lhss, lhs)
		}
		// record this lhs -> rhs relationship
		versionedGraph[lhs] = append(versionedGraph[lhs], rhs)
	}

	// the effective version of a module is the highest one in the graph (minimal version selection);
	// a main module is written without a version and is used as it is
	effectiveVersions := map[string]string{}
	for lhs, rhss := range versionedGraph {
		for _, m := range append([]module{lhs}, rhss...) {
			if _, main := versionedGraph[module{name: m.name}]; !main && versionGreater(m.version, effectiveVersions[m.name]) {
				effectiveVersions[m.name] = m.version
			}
		}
	}

	type edge struct {
		from module
		to   module
	}

	// figure out which modules in the graph are reachable from the effective versions required by our main modules
	reachableModules := map[string]module{}
	// start with our main modules
	var toVisit []edge
	for _, m := range versionedMainModules {
		toVisit = append(toVisit, edge{to: m})
	}
	for len(toVisit) > 0 {
		from := toVisit[0].from
		v := toVisit[0].to
		toVisit = toVisit[1:]
		if _, reachable := reachableModules[v.name]; reachable {
			// already flagged as reachable
			continue
		}
		// mark as reachable
		reachableModules[v.name] = from
		// replace with the effective version
		v.version = effectiveVersions[v.name]
		// queue dependants of this to check for reachability
		for _, m := range versionedGraph[v] {
			toVisit = append(toVisit, edge{from: v, to: m})
		}
	}

	for _, lhs := range lhss {
		if _, reachable := reachableModules[lhs.name]; !reachable {
			// this is not reachable via required versions, skip it
			continue
		}
		if effectiveVersions[lhs.name] != lhs.version {
			// this is not the effective version in our graph, skip it
			continue
		}
		// fmt.Println(lhs.name, "via", reachableModules[lhs.name])

		for _, rhs := range versionedGraph[lhs] {
			// we don't want to add the same dep again
			if !contains(graph[lhs.name], rhs.name) {
				graph[lhs.name] = append(graph[lhs.name], rhs.name)
			}

			// if the LHS is a mainModule
			// then RHS is a direct dep else transitive dep
			if contains(depGraph.MainModules, lhs.name) && contains(depGraph.MainModules, rhs.name) {
				continue
			} else if contains(depGraph.MainModules, lhs.name) {
				if !contains(depGraph.DirectDepList, rhs.name) {
					// fmt.Println(rhs.name, "via", lhs)
					depGraph.DirectDepList = append(depGraph.DirectDepList, rhs.name)
				}
			} else if !contains(depGraph.MainModules, lhs.name) {
				if !contains(depGraph.TransDepList, rhs.name) {
					// fmt.Println(rhs.name, "via", lhs)
					depGraph.TransDepList = append(depGraph.TransDepList, rhs.name)
				}
			}
		}
	}

	depGraph.Graph = graph
	depGraph.Versions = effectiveVersions

	return depGraph
}

func applyModuleExclusions(depGraph DependencyOverview, patterns []string) DependencyOverview {
	if len(patterns) == 0 {
		return depGraph
	}

	mainModules := make([]string, 0, len(depGraph.MainModules))
	mainSet := map[string]bool{}
	for _, m := range depGraph.MainModules {
		if moduleExcluded(m, patterns) {
			continue
		}
		mainModules = append(mainModules, m)
		mainSet[m] = true
	}
	if len(mainModules) == 0 {
		return DependencyOverview{
			Graph:         map[string][]string{},
			DirectDepList: []string{},
			TransDepList:  []string{},
			MainModules:   []string{},
			Versions:      map[string]string{},
		}
	}

	reachable := map[string]bool{}
	queue := append([]string{}, mainModules...)
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if reachable[current] {
			continue
		}
		reachable[current] = true
		for _, next := range depGraph.Graph[current] {
			if moduleExcluded(next, patterns) {
				continue
			}
			if !reachable[next] {
				queue = append(queue, next)
			}
		}
	}

	filteredGraph := map[string][]string{}
	directSeen := map[string]bool{}
	transSeen := map[string]bool{}
	var directDeps []string
	var transDeps []string
	for lhs, rhsList := range depGraph.Graph {
		if !reachable[lhs] {
			continue
		}
		for _, rhs := range rhsList {
			if !reachable[rhs] {
				continue
			}
			filteredGraph[lhs] = append(filteredGraph[lhs], rhs)
			if mainSet[lhs] {
				if !mainSet[rhs] && !directSeen[rhs] {
					directSeen[rhs] = true
					directDeps = append(directDeps, rhs)
				}
				continue
			}
			if !mainSet[rhs] && !transSeen[rhs] {
				transSeen[rhs] = true
				transDeps = append(transDeps, rhs)
			}
		}
	}
	sort.Strings(directDeps)
	sort.Strings(transDeps)

	filteredVersions := map[string]string{}
	for module, version := range depGraph.Versions {
		if reachable[module] {
			filteredVersions[module] = version
		}
	}

	return DependencyOverview{
		Graph:         filteredGraph,
		DirectDepList: directDeps,
		TransDepList:  transDeps,
		MainModules:   mainModules,
		Versions:      filteredVersions,
	}
}

func moduleExcluded(modulePath string, patterns []string) bool {
	for _, pattern := range patterns {
		if matchModulePattern(modulePath, pattern) {
			return true
		}
	}
	return false
}

func matchModulePattern(modulePath, pattern string) bool {
	matched, err := path.Match(pattern, modulePath)
	return err == nil && matched
}

// versionGreater compares module versions with numeric major/minor/patch
// ordering for v-prefixed semver-like versions and falls back to lexical
// ordering for non-semver fixtures.
func versionGreater(a, b string) bool {
	if a == b {
		return false
	}
	if cmp, ok := compareSemverLike(a, b); ok {
		return cmp > 0
	}
	return a > b
}

func compareSemverLike(a, b string) (int, bool) {
	pa, oka := parseSemverLike(a)
	pb, okb := parseSemverLike(b)
	if !oka || !okb {
		return 0, false
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1, true
		}
		if pa[i] > pb[i] {
			return 1, true
		}
	}
	return comparePrerelease(prerelease(a), prerelease(b)), true
}

// prerelease returns the pre-release part of a version, without build metadata.
func prerelease(v string) string {
	v, _, _ = strings.Cut(v, "+")
	_, pre, _ := strings.Cut(v, "-")
	return pre
}

// comparePrerelease orders pre-release strings as semver does: a release is
// newer than its pre-releases and pseudo-versions, and numeric identifiers
// compare as numbers and sort before the others.
func comparePrerelease(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return 1
	}
	if b == "" {
		return -1
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		x, y := as[i], bs[i]
		if x == y {
			continue
		}
		if nx, ny := isAllDigits(x), isAllDigits(y); nx != ny {
			if nx {
				return -1
			}
			return 1
		} else if nx && len(x) != len(y) {
			return len(x) - len(y)
		}
		if x < y {
			return -1
		}
		return 1
	}
	return len(as) - len(bs)
}

func parseSemverLike(v string) ([3]int, bool) {
	var out [3]int
	if len(v) < 2 || v[0] != 'v' {
		return out, false
	}
	core := strings.TrimPrefix(v, "v")
	if idx := strings.IndexAny(core, "-+"); idx >= 0 {
		core = core[:idx]
	}
	parts := strings.Split(core, ".")
	if len(parts) < 2 {
		return out, false
	}
	if len(parts) == 2 {
		parts = append(parts, "0")
	}
	if len(parts) != 3 {
		return out, false
	}
	for i := range 3 {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
