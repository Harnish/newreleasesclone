package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

func fetchGitHubReleases(project Project) []Release {
	repoPath := strings.TrimPrefix(project.RepoURL, "https://github.com/")
	repoPath = strings.TrimSuffix(repoPath, ".git")

	url := fmt.Sprintf("https://api.github.com/repos/%s/releases?per_page=30", repoPath)
	resp, err := fetch(url, maxBody)
	if err != nil {
		log.Printf("⚠ GitHub API error for %s: %v", project.Name, err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Printf("⚠ GitHub API returned %d for %s", resp.StatusCode, project.Name)
		return nil
	}

	var ghReleases []struct {
		ID          int    `json:"id"`
		TagName     string `json:"tag_name"`
		Name        string `json:"name"`
		Draft       bool   `json:"draft"`
		Prerelease  bool   `json:"prerelease"`
		Body        string `json:"body"`
		PublishedAt string `json:"published_at"`
		HtmlUrl     string `json:"html_url"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&ghReleases); err != nil {
		log.Printf("⚠ Failed to parse GitHub response for %s: %v", project.Name, err)
		return nil
	}

	var releases []Release
	for _, gh := range ghReleases {
		if gh.Draft {
			continue
		}
		pubTime, _ := time.Parse(time.RFC3339, gh.PublishedAt)
		releases = append(releases, Release{
			ID:           fmt.Sprintf("gh_%d", gh.ID),
			Name:         project.Name,
			Version:      gh.TagName,
			Platform:     "github",
			URL:          gh.HtmlUrl,
			PublishedAt:  pubTime,
			Description:  truncate(gh.Body, 200),
			ReleaseNotes: gh.Body,
			Prerelease:   gh.Prerelease,
		})
	}

	return releases
}

// Package-registry base URLs; vars so tests can point them at httptest servers.
var (
	npmRegistryURL = "https://registry.npmjs.org"
	pypiBaseURL    = "https://pypi.org"
)

func npmPackageName(project Project) string {
	if strings.HasPrefix(project.RepoURL, "https://www.npmjs.com/package/") {
		return strings.TrimPrefix(project.RepoURL, "https://www.npmjs.com/package/")
	}
	if strings.Contains(project.RepoURL, "github.com/facebook/react") {
		return "react" // legacy entry
	}
	return project.Name
}

func fetchNPMVersions(project Project) []Release {
	pkgName := npmPackageName(project)

	url := fmt.Sprintf("%s/%s", npmRegistryURL, pkgName)
	resp, err := fetch(url, maxBodyLarge)
	if err != nil {
		log.Printf("⚠ NPM API error for %s: %v", project.Name, err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Printf("⚠ NPM API returned %d for %s", resp.StatusCode, project.Name)
		return nil
	}

	var npmData struct {
		Versions map[string]struct {
			Version string `json:"version"`
		} `json:"versions"`
		DistTags struct {
			Latest string `json:"latest"`
		} `json:"dist-tags"`
		Time map[string]string `json:"time"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&npmData); err != nil {
		log.Printf("⚠ Failed to parse NPM response for %s: %v", project.Name, err)
		return nil
	}

	var releases []Release
	for v := range npmData.Versions {
		t, ok := npmData.Time[v]
		if !ok {
			continue // no publish time: can't place it, and a fake "now" would outrank real releases
		}
		pubTime, err := time.Parse(time.RFC3339, t)
		if err != nil {
			continue
		}
		releases = append(releases, Release{
			ID:          fmt.Sprintf("npm_%s", v),
			Name:        project.Name,
			Version:     v,
			Platform:    "npm",
			URL:         fmt.Sprintf("https://www.npmjs.com/package/%s/v/%s", pkgName, v),
			PublishedAt: pubTime,
			Description: "NPM Package Version",
			Prerelease:  isPrerelease(v),
		})
	}

	return newestReleases(releases)
}

func fetchPyPIReleases(project Project) []Release {
	pkgName := project.Name

	url := fmt.Sprintf("%s/pypi/%s/json", pypiBaseURL, pkgName)
	resp, err := fetch(url, maxBody)
	if err != nil {
		log.Printf("⚠ PyPI API error for %s: %v", project.Name, err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Printf("⚠ PyPI API returned %d for %s", resp.StatusCode, project.Name)
		return nil
	}

	var pypiData struct {
		Releases map[string][]struct {
			UploadTime string `json:"upload_time_iso_8601"`
		} `json:"releases"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&pypiData); err != nil {
		log.Printf("⚠ Failed to parse PyPI response for %s: %v", project.Name, err)
		return nil
	}

	var releases []Release
	for v, files := range pypiData.Releases {
		// First upload is when the version was published. Versions with no
		// files (all deleted) aren't installable, so they aren't releases.
		var pubTime time.Time
		for _, f := range files {
			t, err := time.Parse(time.RFC3339, f.UploadTime)
			if err == nil && (pubTime.IsZero() || t.Before(pubTime)) {
				pubTime = t
			}
		}
		if pubTime.IsZero() {
			continue
		}
		releases = append(releases, Release{
			ID:          fmt.Sprintf("pypi_%s", v),
			Name:        project.Name,
			Version:     v,
			Platform:    "pypi",
			URL:         fmt.Sprintf("https://pypi.org/project/%s/%s/", pkgName, v),
			PublishedAt: pubTime,
			Description: "PyPI Package Version",
			Prerelease:  isPrerelease(v),
		})
	}

	return newestReleases(releases)
}

func dockerRepo(project Project) string {
	if strings.HasPrefix(project.RepoURL, "https://hub.docker.com/r/") {
		return strings.TrimSuffix(strings.TrimPrefix(project.RepoURL, "https://hub.docker.com/r/"), "/")
	}
	if !strings.Contains(project.Name, "/") {
		return "library/" + project.Name
	}
	return project.Name
}

// dockerTagTime returns the first parseable timestamp. Docker Hub dropped
// last_pushed; tag_last_pushed / last_updated carry the date now. Zero if none.
func dockerTagTime(candidates ...string) time.Time {
	for _, c := range candidates {
		if t, err := time.Parse(time.RFC3339, c); err == nil {
			return t
		}
	}
	return time.Time{}
}

func fetchDockerTags(project Project) []Release {
	repo := dockerRepo(project)

	url := fmt.Sprintf("https://hub.docker.com/v2/repositories/%s/tags?page_size=10", repo)
	resp, err := fetch(url, maxBody)
	if err != nil {
		log.Printf("⚠ Docker Hub API error for %s: %v", project.Name, err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Printf("⚠ Docker Hub API returned %d for %s", resp.StatusCode, project.Name)
		return nil
	}

	var dockerData struct {
		Results []struct {
			Name          string `json:"name"`
			TagLastPushed string `json:"tag_last_pushed"`
			LastUpdated   string `json:"last_updated"`
			LastPushed    string `json:"last_pushed"` // older API shape
		} `json:"results"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&dockerData); err != nil {
		log.Printf("⚠ Failed to parse Docker response for %s: %v", project.Name, err)
		return nil
	}

	var releases []Release
	for _, tag := range dockerData.Results {
		pubTime := dockerTagTime(tag.TagLastPushed, tag.LastUpdated, tag.LastPushed)
		releases = append(releases, Release{
			ID:          fmt.Sprintf("docker_%s", tag.Name),
			Name:        project.Name,
			Version:     tag.Name,
			Platform:    "docker",
			URL:         fmt.Sprintf("https://hub.docker.com/r/%s/tags", repo),
			PublishedAt: pubTime,
			Description: "Docker Image Tag",
			Prerelease:  isPrerelease(tag.Name),
		})
	}

	return releases
}

func fetchGitLabReleases(project Project) []Release {
	repoPath := strings.TrimPrefix(project.RepoURL, "https://gitlab.com/")
	repoPath = strings.TrimSuffix(repoPath, ".git")
	projectID := strings.ReplaceAll(repoPath, "/", "%2F")

	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/releases?per_page=10", projectID)
	resp, err := fetch(url, maxBody)
	if err != nil {
		log.Printf("⚠ GitLab API error for %s: %v", project.Name, err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		log.Printf("⚠ GitLab API returned %d for %s", resp.StatusCode, project.Name)
		return nil
	}

	var glReleases []struct {
		TagName     string `json:"tag_name"`
		Name        string `json:"name"`
		Description string `json:"description"`
		CreatedAt   string `json:"created_at"`
		WebUrl      string `json:"web_url"`
		Upcoming    bool   `json:"upcoming_release"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&glReleases); err != nil {
		log.Printf("⚠ Failed to parse GitLab response for %s: %v", project.Name, err)
		return nil
	}

	var releases []Release
	for _, gl := range glReleases {
		pubTime, _ := time.Parse(time.RFC3339, gl.CreatedAt)
		releases = append(releases, Release{
			ID:           fmt.Sprintf("gl_%s", gl.TagName),
			Name:         project.Name,
			Version:      gl.TagName,
			Platform:     "gitlab",
			URL:          gl.WebUrl,
			PublishedAt:  pubTime,
			Description:  truncate(gl.Description, 200),
			ReleaseNotes: gl.Description,
			Prerelease:   gl.Upcoming || isPrerelease(gl.TagName),
		})
	}

	return releases
}

var (
	// prereleaseWord: alpha/beta/rc/... delimited by non-letters, e.g. "1.0.0-rc.1", "2.0-beta", "nightly".
	prereleaseWord = regexp.MustCompile(`(?i)(^|[^a-z])(alpha|beta|rc|pre|preview|dev|canary|experimental|nightly|snapshot|next|unstable)([^a-z]|$)`)
	// prereleaseShort: PEP 440 style "1.0a1", "1.0b2", "1.0rc1".
	prereleaseShort = regexp.MustCompile(`(?i)\d(a|b|rc)\d+($|[.\-+_])`)
)

// isPrerelease guesses from a version/tag string for platforms whose API has
// no prerelease flag (npm, PyPI, Docker, Helm repos). Docker tags like
// "1.2.3-alpine" or "latest" are deliberately not treated as prereleases.
func isPrerelease(version string) bool {
	return prereleaseWord.MatchString(version) || prereleaseShort.MatchString(version)
}

const (
	maxBody      = 16 << 20 // GitHub, PyPI, Docker, GitLab, Artifact Hub (largest seen: ~3 MB)
	maxBodyLarge = 64 << 20 // npm packuments and Helm index.yaml (largest seen: ~16 MB)
)

// fetch GETs url and caps the response body at limit bytes, so a hostile or
// broken upstream can't exhaust memory. Reading past the cap fails with
// *http.MaxBytesError, which the callers' decoders surface as a parse error.
func fetch(url string, limit int64) (*http.Response, error) {
	return fetchVia(http.DefaultClient, url, limit)
}

// guardedClient is for fetches whose host is user-supplied: Helm repo indexes,
// and icon downloads (their URLs can come from a Helm repo). Its transport
// re-checks the resolved IP on every connection (including redirect hops) and
// honours GITLAB_ALLOWED_HOSTS for internal repos. Redirects must stay on https.
var guardedClient = &http.Client{
	Timeout:       30 * time.Second,
	Transport:     gitLabHTTPTransport,
	CheckRedirect: httpsOnlyRedirects,
}

// strictClient is guardedClient without the GITLAB_ALLOWED_HOSTS exemption: it
// always refuses private addresses. Use it for URLs that come from third-party
// content, which must never be able to aim the server at an allowlisted host.
var strictClient = &http.Client{
	Timeout:       30 * time.Second,
	Transport:     &http.Transport{DialContext: gitLabGuardedDialer.DialContext},
	CheckRedirect: httpsOnlyRedirects,
}

func httpsOnlyRedirects(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect to non-https URL %s", req.URL)
	}
	if len(via) >= 5 {
		return fmt.Errorf("stopped after 5 redirects")
	}
	return nil
}

// githubAPIToken (GITHUB_TOKEN) authenticates api.github.com requests: 5,000
// requests/hour instead of 60. Operator-set; it should have no access to
// private repos, since any user could add one by URL and read its releases.
var githubAPIToken = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))

func fetchVia(client *http.Client, url string, limit int64) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// Some hosts (Wikimedia, for one) reject Go's default User-Agent.
	req.Header.Set("User-Agent", "newreleases/"+buildVersion()+" (+https://github.com/Harnish/newreleases)")
	// Exact host and https only. Go drops Authorization on a redirect to another host.
	if githubAPIToken != "" && req.URL.Scheme == "https" && req.URL.Host == "api.github.com" {
		req.Header.Set("Authorization", "Bearer "+githubAPIToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength > limit {
		resp.Body.Close()
		return nil, fmt.Errorf("response too large: %d bytes (limit %d)", resp.ContentLength, limit)
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, limit) // nil writer is fine; Close closes the original body
	return resp, nil
}

const (
	keepStable     = 10 // newest stable releases kept per project
	keepPrerelease = 5  // newest prereleases kept, so a run of rc's can't crowd stable out
)

// newestReleases orders rels newest-published first (ties: higher version
// string first, so output is deterministic despite map iteration upstream) and
// keeps the newest keepStable stable and keepPrerelease prerelease entries.
// Ordering by publish time sidesteps comparing semver/PEP 440 strings, where
// plain string order puts "9.0.0" above "10.0.0".
func newestReleases(rels []Release) []Release {
	sort.Slice(rels, func(i, j int) bool {
		if !rels[i].PublishedAt.Equal(rels[j].PublishedAt) {
			return rels[i].PublishedAt.After(rels[j].PublishedAt)
		}
		return rels[i].Version > rels[j].Version
	})
	var out []Release
	stable, pre := 0, 0
	for _, r := range rels {
		if r.Prerelease {
			if pre < keepPrerelease {
				pre++
				out = append(out, r)
			}
		} else if stable < keepStable {
			stable++
			out = append(out, r)
		}
	}
	return out
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

var artifacthubBaseURL = "https://artifacthub.io"

func fetchHelmArtifactHub(project Project) []Release {
	rawURL := strings.TrimSuffix(project.RepoURL, "/")
	path := strings.TrimPrefix(rawURL, "https://artifacthub.io/packages/helm/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		log.Printf("⚠ Invalid Artifact Hub URL for %s: %s", project.Name, project.RepoURL)
		return nil
	}
	repoName, chartName := parts[0], parts[1]

	listURL := fmt.Sprintf("%s/api/v1/packages/helm/%s/%s", artifacthubBaseURL, repoName, chartName)
	resp, err := fetch(listURL, maxBody)
	if err != nil {
		log.Printf("⚠ Artifact Hub API error for %s: %v", project.Name, err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("⚠ Artifact Hub API returned %d for %s", resp.StatusCode, project.Name)
		return nil
	}

	var pkgData struct {
		Description       string `json:"description"`
		AvailableVersions []struct {
			Version    string `json:"version"`
			TS         int64  `json:"ts"`
			Prerelease bool   `json:"prerelease"`
		} `json:"available_versions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pkgData); err != nil {
		log.Printf("⚠ Failed to parse Artifact Hub response for %s: %v", project.Name, err)
		return nil
	}

	type versionEntry struct {
		version    string
		ts         int64
		prerelease bool
	}

	// Same window as newestReleases: keepStable stable plus keepPrerelease prereleases.
	var stable []versionEntry
	nStable, nPre := 0, 0
	for _, v := range pkgData.AvailableVersions {
		if v.Prerelease {
			if nPre < keepPrerelease {
				nPre++
				stable = append(stable, versionEntry{v.Version, v.TS, true})
			}
		} else if nStable < keepStable {
			nStable++
			stable = append(stable, versionEntry{v.Version, v.TS, false})
		}
	}

	var releases []Release
	for _, v := range stable {
		detailURL := fmt.Sprintf("%s/api/v1/packages/helm/%s/%s/%s", artifacthubBaseURL, repoName, chartName, v.version)
		detailResp, err := fetch(detailURL, maxBody)
		if err != nil {
			log.Printf("⚠ Artifact Hub version detail error for %s@%s: %v", project.Name, v.version, err)
			continue
		}
		if detailResp.StatusCode != 200 {
			log.Printf("⚠ Artifact Hub version detail returned %d for %s@%s", detailResp.StatusCode, project.Name, v.version)
			detailResp.Body.Close()
			continue
		}
		var detail struct {
			AppVersion string `json:"app_version"`
		}
		err = json.NewDecoder(detailResp.Body).Decode(&detail)
		detailResp.Body.Close()
		if err != nil {
			log.Printf("⚠ Failed to parse Artifact Hub version detail for %s@%s: %v", project.Name, v.version, err)
			continue
		}

		version := v.version
		if detail.AppVersion != "" {
			version = fmt.Sprintf("%s (app %s)", v.version, detail.AppVersion)
		}
		releases = append(releases, Release{
			ID:          fmt.Sprintf("helm_ah_%s", v.version),
			Name:        project.Name,
			Version:     version,
			Platform:    "helm-artifacthub",
			URL:         project.RepoURL,
			PublishedAt: time.Unix(v.ts, 0),
			Description: truncate(pkgData.Description, 200),
			Prerelease:  v.prerelease,
		})
	}

	return releases
}

type helmIndex struct {
	Entries map[string][]helmChartVersion `yaml:"entries"`
}

type helmChartVersion struct {
	Version     string   `yaml:"version"`
	AppVersion  string   `yaml:"appVersion"`
	Created     string   `yaml:"created"`
	URLs        []string `yaml:"urls"`
	Icon        string   `yaml:"icon"`
	Description string   `yaml:"description"`
}

// helmRepoEntries downloads a Helm repo's index.yaml and returns the versions
// of project.Name's chart, or nil (after logging why).
func helmRepoEntries(project Project) []helmChartVersion {
	if !strings.HasPrefix(project.RepoURL, "https://") {
		log.Printf("⚠ Helm repo URL must use HTTPS: %s", project.RepoURL)
		return nil
	}
	indexURL := strings.TrimSuffix(project.RepoURL, "/") + "/index.yaml"
	resp, err := fetchVia(guardedClient, indexURL, maxBodyLarge)
	if err != nil {
		log.Printf("⚠ Helm repo index error for %s: %v", project.Name, err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("⚠ Helm repo index returned %d for %s", resp.StatusCode, project.Name)
		return nil
	}

	var idx helmIndex
	if err := yaml.NewDecoder(resp.Body).Decode(&idx); err != nil {
		log.Printf("⚠ Failed to parse Helm index for %s: %v", project.Name, err)
		return nil
	}

	entries, ok := idx.Entries[project.Name]
	if !ok || len(entries) == 0 {
		log.Printf("⚠ Chart %q not found in Helm repo %s", project.Name, project.RepoURL)
		return nil
	}
	return entries
}

func fetchHelmRepo(project Project) []Release {
	entries := helmRepoEntries(project)
	if entries == nil {
		return nil
	}

	var releases []Release
	for _, e := range entries {
		pubTime, err := time.Parse(time.RFC3339, e.Created)
		if err != nil {
			continue // undated: can't place it, and a fake "now" would outrank real releases
		}
		url := project.RepoURL
		if len(e.URLs) > 0 {
			url = e.URLs[0]
		}
		version := e.Version
		if e.AppVersion != "" {
			version = fmt.Sprintf("%s (app %s)", e.Version, e.AppVersion)
		}
		releases = append(releases, Release{
			ID:          fmt.Sprintf("helm_repo_%s", e.Version),
			Name:        project.Name,
			Version:     version,
			Platform:    "helm-repo",
			URL:         url,
			PublishedAt: pubTime,
			Description: "Helm Chart",
			// Chart versions are SemVer, where any "-suffix" marks a prerelease.
			Prerelease: strings.Contains(e.Version, "-") || isPrerelease(e.Version),
		})
	}

	return newestReleases(releases)
}
