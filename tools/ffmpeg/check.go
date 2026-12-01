package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// githubAPI is GitHub's REST API, which tests replace with a local server.
var githubAPI = "https://api.github.com"

// The states -check reports for release releaseTag against the manifest.
const (
	// statePublished: every asset is there, and every library and framework has the manifest's SHA-256.
	statePublished = "published"
	// stateMissing: there is no release under releaseTag.
	stateMissing = "missing"
	// stateIncomplete: the release lacks some of the assets -natives writes.
	stateIncomplete = "incomplete"
	// stateMismatch: the release is complete, but the manifest names another release or SHA-256s its assets do not have.
	stateMismatch = "mismatch"
)

// releaseCheck is what checkRelease found: the state and, unless published, what is wrong.
type releaseCheck struct {
	state    string
	problems []string
}

// message is the line -check fails with, saying what to do about it.
func (c releaseCheck) message() string {
	const workflow = "run the FFmpeg libraries workflow (.github/workflows/ffmpeg.yml)"
	switch c.state {
	case stateMissing:
		return fmt.Sprintf("release %s is not published; %s", releaseTag, workflow)
	case stateIncomplete:
		return fmt.Sprintf("release %s misses %s; %s", releaseTag, strings.Join(c.problems, ", "), workflow)
	case stateMismatch:
		return fmt.Sprintf("nsgo-natives.yaml does not match release %s: %s; merge the manifest the FFmpeg libraries workflow pushed to branch ffmpeg/%s, or publish under a new releaseTag", releaseTag, strings.Join(c.problems, "; "), releaseTag)
	}
	return ""
}

// manifestEntries reads the libraries and frameworks of pkg/nsgo-natives.yaml as their URLs and SHA-256s.
func manifestEntries(pkg string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(pkg, "nsgo-natives.yaml"))
	if err != nil {
		return nil, err
	}
	var m struct {
		Libraries map[string][]struct {
			URL    string `yaml:"url"`
			SHA256 string `yaml:"sha256"`
		} `yaml:"libraries"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("nsgo-natives.yaml: %w", err)
	}
	entries := map[string]string{}
	for _, libs := range m.Libraries {
		for _, lib := range libs {
			entries[lib.URL] = lib.SHA256
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("nsgo-natives.yaml declares no libraries")
	}
	return entries, nil
}

// releaseAsset is an asset as GitHub's API lists it; digest is "sha256:<hex>" for assets uploaded since mid-2025.
type releaseAsset struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Digest string `json:"digest"`
}

// releaseAssets lists the uploaded assets of release tag by name, or returns nil, nil when there is no such release. It sends GITHUB_TOKEN, or GH_TOKEN, when set, as CI's unauthenticated requests share a small rate limit.
func releaseAssets(tag string) (map[string]releaseAsset, error) {
	var release struct {
		ID int64 `json:"id"`
	}
	found, err := getJSON(githubAPI+"/repos/"+releaseRepo+"/releases/tags/"+tag, &release)
	if err != nil || !found {
		return nil, err
	}
	assets := map[string]releaseAsset{}
	for page := 1; ; page++ {
		var list []releaseAsset
		url := fmt.Sprintf("%s/repos/%s/releases/%d/assets?per_page=100&page=%d", githubAPI, releaseRepo, release.ID, page)
		if _, err := getJSON(url, &list); err != nil {
			return nil, err
		}
		for _, a := range list {
			// An upload that broke off stays listed with the state "open".
			if a.State == "uploaded" {
				assets[a.Name] = a
			}
		}
		if len(list) < 100 {
			return assets, nil
		}
	}
}

// getJSON decodes url's JSON into v, reporting false for a 404.
func getJSON(url string, v any) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, json.NewDecoder(resp.Body).Decode(v)
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("%s: %s", url, resp.Status)
}

// checkRelease compares release releaseTag with the manifest in pkg: the release must hold every asset -natives writes, the libraries and frameworks the manifest declares, every archive and the source, and the manifest must declare them at releaseURL with their SHA-256s.
func checkRelease(pkg string) (releaseCheck, error) {
	entries, err := manifestEntries(pkg)
	if err != nil {
		return releaseCheck{}, err
	}
	assets, err := releaseAssets(releaseTag)
	if err != nil {
		return releaseCheck{}, err
	}
	if assets == nil {
		return releaseCheck{state: stateMissing}, nil
	}
	// The manifest names the libraries, whose file names come from the build; the archives and source are the same for every build.
	want := map[string]string{}
	var mismatched []string
	for url, sum := range entries {
		if !strings.HasPrefix(url, releaseURL) {
			mismatched = append(mismatched, url+" is not under release "+releaseTag)
		}
		want[path.Base(url)] = sum
	}
	for _, t := range targets {
		want[archiveFile(t.name)] = ""
	}
	for _, name := range []string{ffmpegSource.name, lameSource.name, patchName} {
		want[name] = ""
	}
	var missing []string
	for name, sum := range want {
		a, ok := assets[name]
		switch {
		case !ok:
			missing = append(missing, name)
		case sum != "" && a.Digest != "" && a.Digest != "sha256:"+sum:
			mismatched = append(mismatched, fmt.Sprintf("%s is %s, the manifest says sha256:%s", name, a.Digest, sum))
		}
	}
	slices.Sort(missing)
	slices.Sort(mismatched)
	switch {
	case len(missing) > 0:
		return releaseCheck{state: stateIncomplete, problems: missing}, nil
	case len(mismatched) > 0:
		return releaseCheck{state: stateMismatch, problems: mismatched}, nil
	}
	return releaseCheck{state: statePublished}, nil
}

// runCheck prints the state of release releaseTag against pkg's manifest to stdout, for a workflow to branch on, and fails with what to do unless it is published. In GitHub Actions the failure is an error annotation, the first thing a failed run shows.
func runCheck(pkg string) {
	c, err := checkRelease(pkg)
	if err != nil {
		fail(fmt.Errorf("checking release %s: %w", releaseTag, err))
	}
	fmt.Println(c.state)
	if c.state == statePublished {
		return
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Fprintf(os.Stderr, "::error title=FFmpeg release %s::%s\n", releaseTag, c.message())
	}
	fail(fmt.Errorf("%s", c.message()))
}
