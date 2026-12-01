package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestCheckRelease runs checkRelease against a local stand-in for GitHub's API, covering each state it reports.
func TestCheckRelease(t *testing.T) {
	const sumA, sumB = "aa", "bb"
	manifest := fmt.Sprintf("version: 2\nlibraries:\n  macos_arm64:\n    - name: libavutil.61.dylib\n      url: %smacos_arm64-libavutil.61.dylib\n      sha256: %q\n      licenses: [notices/COPYING.LGPLv2.1]\n  ios:\n    - name: libavutil.framework\n      url: %sios-libavutil\n      sha256: %q\n  tvos: []\n", releaseURL, sumA, releaseURL, sumB)
	complete := func() []releaseAsset {
		assets := []releaseAsset{
			{Name: "macos_arm64-libavutil.61.dylib", State: "uploaded", Digest: "sha256:" + sumA},
			{Name: "ios-libavutil", State: "uploaded", Digest: "sha256:" + sumB},
		}
		for _, tg := range targets {
			assets = append(assets, releaseAsset{Name: archiveFile(tg.name), State: "uploaded", Digest: "sha256:zip"})
		}
		for _, name := range []string{ffmpegSource.name, lameSource.name, patchName} {
			assets = append(assets, releaseAsset{Name: name, State: "uploaded"})
		}
		return assets
	}
	for _, tc := range []struct {
		name     string
		manifest string
		assets   []releaseAsset // nil: no release
		state    string
		problem  string
	}{
		{name: "published", manifest: manifest, assets: complete(), state: statePublished},
		{name: "missing", manifest: manifest, state: stateMissing},
		{
			name: "incomplete", manifest: manifest,
			assets: slices.DeleteFunc(complete(), func(a releaseAsset) bool { return a.Name == "ios-libavutil" }),
			state:  stateIncomplete, problem: "ios-libavutil",
		},
		{
			name: "broken upload", manifest: manifest,
			assets: func() []releaseAsset { a := complete(); a[0].State = "starter"; return a }(),
			state:  stateIncomplete, problem: "macos_arm64-libavutil.61.dylib",
		},
		{
			name: "other SHA-256", manifest: strings.Replace(manifest, `"`+sumA+`"`, `"cc"`, 1), assets: complete(),
			state: stateMismatch, problem: "macos_arm64-libavutil.61.dylib is sha256:aa, the manifest says sha256:cc",
		},
		{
			name: "other release", manifest: strings.Replace(manifest, releaseURL+"ios", strings.Replace(releaseURL, releaseTag, "ffmpeg-old", 1)+"ios", 1), assets: complete(),
			state: stateMismatch, problem: "is not under release " + releaseTag,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := t.TempDir()
			if err := os.WriteFile(filepath.Join(pkg, "nsgo-natives.yaml"), []byte(tc.manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case tc.assets == nil:
					http.NotFound(w, r)
				case r.URL.Path == "/repos/"+releaseRepo+"/releases/tags/"+releaseTag:
					json.NewEncoder(w).Encode(map[string]any{"id": 7})
				case r.URL.Path == "/repos/"+releaseRepo+"/releases/7/assets" && r.URL.Query().Get("page") == "1":
					json.NewEncoder(w).Encode(tc.assets)
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.Error(w, "unexpected", http.StatusInternalServerError)
				}
			}))
			defer srv.Close()
			prev := githubAPI
			githubAPI = srv.URL
			defer func() { githubAPI = prev }()

			c, err := checkRelease(pkg)
			if err != nil {
				t.Fatal(err)
			}
			if c.state != tc.state {
				t.Fatalf("state %s, want %s (%v)", c.state, tc.state, c.problems)
			}
			if msg := c.message(); tc.problem != "" && !strings.Contains(msg, tc.problem) {
				t.Errorf("message %q lacks %q", msg, tc.problem)
			}
			if tc.state == stateMissing && !strings.Contains(c.message(), "is not published") {
				t.Errorf("message %q", c.message())
			}
		})
	}
}

// TestCheckReleaseError reports a failing API as an error, not as a missing release, so a workflow never builds and publishes on a transient failure.
func TestCheckReleaseError(t *testing.T) {
	pkg := t.TempDir()
	os.WriteFile(filepath.Join(pkg, "nsgo-natives.yaml"), []byte("libraries:\n  ios:\n    - url: "+releaseURL+"ios-libavutil\n      sha256: \"aa\"\n"), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer srv.Close()
	prev := githubAPI
	githubAPI = srv.URL
	defer func() { githubAPI = prev }()
	if c, err := checkRelease(pkg); err == nil {
		t.Fatalf("got %+v, want an error", c)
	}
}
