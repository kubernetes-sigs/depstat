package cmd

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestResolveRepoFromGoImport(t *testing.T) {
	body := `<html><head>
<meta name="go-import" content="k8s.io/klog git https://github.com/kubernetes/klog.git">
</head></html>`
	got := resolveRepoFromGoImport(body, "k8s.io/klog/v2")
	if got != "kubernetes/klog" {
		t.Fatalf("expected kubernetes/klog, got %q", got)
	}
}

func TestResolveRepoFromGoImportMostSpecificPrefix(t *testing.T) {
	body := `<html><head>
<meta name="go-import" content="example.com git https://github.com/acme/root">
<meta name="go-import" content="example.com/sub git https://github.com/acme/subrepo">
</head></html>`
	got := resolveRepoFromGoImport(body, "example.com/sub/pkg")
	if got != "acme/subrepo" {
		t.Fatalf("expected acme/subrepo, got %q", got)
	}
}

func TestResolveRepoFromGoImportIgnoresNonMatchingOrNonGit(t *testing.T) {
	body := `<html><head>
<meta name="go-import" content="example.com hg https://github.com/acme/wrong-vcs">
<meta name="go-import" content="other.io/mod git https://github.com/acme/other">
</head></html>`
	got := resolveRepoFromGoImport(body, "example.com/mod")
	if got != "" {
		t.Fatalf("expected empty repo, got %q", got)
	}
}

func TestResolveRepoFromGoImportSubdirectoryField(t *testing.T) {
	body := `<html><head>
<meta name="go-import" content="cyphar.com/go-pathrs git https://github.com/cyphar/libpathrs go-pathrs">
</head></html>`
	got := resolveRepoFromGoImport(body, "cyphar.com/go-pathrs")
	if got != "cyphar/libpathrs" {
		t.Fatalf("expected cyphar/libpathrs, got %q", got)
	}
}

func TestResolveGopkgIn(t *testing.T) {
	resolver := knownGitHubMirrors["gopkg.in/"]
	for mod, want := range map[string]string{
		"gopkg.in/yaml.v3":                 "go-yaml/yaml",
		"gopkg.in/check.v1":                "go-check/check",
		"gopkg.in/inf.v0":                  "go-inf/inf",
		"gopkg.in/evanphx/json-patch.v4":   "evanphx/json-patch",
		"gopkg.in/natefinch/lumberjack.v2": "natefinch/lumberjack",
		"gopkg.in/yaml":                    "",
		"gopkg.in/yaml.vX":                 "",
	} {
		if got := resolver(mod); got != want {
			t.Errorf("%s: expected %q, got %q", mod, want, got)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResolveOneVanityURLReadsTagFromNotFoundPage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`<meta name="go-import" content="gonum.org/v1/gonum git https://github.com/gonum/gonum">`)),
			Request:    r,
		}, nil
	})}
	got := resolveOneVanityURL(client, "gonum.org/v1/gonum")
	if got != "gonum/gonum" {
		t.Fatalf("expected gonum/gonum, got %q", got)
	}
}

func TestArchivedRefusesVanityConcurrencyBelowOne(t *testing.T) {
	orig := vanityConcurrency
	defer func() { vanityConcurrency = orig }()

	for _, n := range []int{0, -1} {
		vanityConcurrency = n
		err := runArchived(archivedCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "--vanity-concurrency must be at least 1") {
			t.Errorf("%d: expected an error about --vanity-concurrency, got %v", n, err)
		}
	}
}

func TestCheckArchivedReposFailsWithoutAnAnswer(t *testing.T) {
	orig := http.DefaultTransport
	defer func() { http.DefaultTransport = orig }()

	for name, tc := range map[string]struct {
		status  int
		body    string
		wantErr bool
	}{
		"http error":         {http.StatusUnauthorized, `{"message":"Bad credentials"}`, true},
		"errors and no data": {http.StatusOK, `{"errors":[{"message":"API rate limit exceeded"}]}`, true},
		"one repo not found": {http.StatusOK, `{"data":{"r0":null},"errors":[{"message":"Could not resolve to a Repository"}]}`, false},
	} {
		http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: tc.status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(tc.body)),
				Request:    r,
			}, nil
		})
		_, warnings, err := checkArchivedRepos([]string{"acme/gone"}, "token")
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: got error %v, want error %v", name, err, tc.wantErr)
		}
		if !tc.wantErr && len(warnings) == 0 {
			t.Errorf("%s: expected a warning", name)
		}
	}
}
