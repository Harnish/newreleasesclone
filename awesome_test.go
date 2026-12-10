package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestBuildAwesomeReadmeGroupsByPlatform(t *testing.T) {
	targets := []GitLabSyncTarget{
		{RepoName: "kubernetes", RepoURL: "https://github.com/kubernetes/kubernetes", Platform: "github"},
		{RepoName: "zeta", RepoURL: "https://github.com/o/zeta", Platform: "github",
			GitLabProjectPath: "https://gitlab.local/backups/o/zeta.git"},
		{RepoName: "some-gl-project", RepoURL: "https://gitlab.com/o/some-gl-project", Platform: "gitlab"},
	}
	out := buildAwesomeReadme(targets, nil, nil)

	githubIdx := strings.Index(out, "## GitHub")
	gitlabIdx := strings.Index(out, "## GitLab")
	if githubIdx == -1 || gitlabIdx == -1 {
		t.Fatalf("expected both ## GitHub and ## GitLab sections, got:\n%s", out)
	}
	// Alphabetical within a group: kubernetes before zeta.
	if strings.Index(out, "kubernetes") > strings.Index(out, "zeta") {
		t.Errorf("expected kubernetes to sort before zeta within the GitHub section:\n%s", out)
	}
	if !strings.Contains(out, "[kubernetes](https://github.com/kubernetes/kubernetes)") {
		t.Errorf("expected a markdown link for kubernetes, got:\n%s", out)
	}
	if !strings.Contains(out, "[zeta](https://gitlab.local/backups/o/zeta)") {
		t.Errorf("expected zeta to link its local GitLab backup, got:\n%s", out)
	}
}

func TestBuildAwesomeReadmeEmpty(t *testing.T) {
	out := buildAwesomeReadme(nil, nil, nil)
	if !strings.Contains(out, "No synced repos yet") {
		t.Errorf("expected empty-state message, got:\n%s", out)
	}
}

func TestSyncAwesomePageNoOpWhenDisabled(t *testing.T) {
	s := newTestStore(t)
	oldStore := store
	store = s
	defer func() { store = oldStore }()

	userID, _ := newTestAuth(t, s)
	if err := s.syncAwesomePage(userID); err != nil {
		t.Fatalf("syncAwesomePage() with no gitlab_settings row = %v, want nil (no-op)", err)
	}
}

func TestSyncAwesomePageCreatesAndPushes(t *testing.T) {
	withLoopbackAllowedForTests(t)
	s := newTestStore(t)
	oldStore := store
	store = s
	defer func() { store = oldStore }()

	userID, _ := newTestAuth(t, s)
	repoID, _ := s.AddRepo(userID, Project{Name: "repo", Platform: "github", RepoURL: "https://github.com/o/r"})

	bareDir := t.TempDir()
	runGitCmd(t, bareDir, "init", "--bare", "-b", "main")
	bareURL := "file://" + bareDir

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"username": "alice"}`)
	})
	mux.HandleFunc("/api/v4/projects/"+url.PathEscape("alice/my-awesome"), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"http_url_to_repo": bareURL})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	s.SaveGitLabSettings(userID, srv.URL, "tok", "")
	s.SetAwesomeConfig(userID, "my-awesome", true)
	s.SetProjectGitLabSync(userID, repoID, true, "daily")

	if err := s.syncAwesomePage(userID); err != nil {
		t.Fatalf("syncAwesomePage() error = %v", err)
	}

	settings, _ := s.GetGitLabSettings(userID)
	if settings.AwesomeGitLabPath != bareURL {
		t.Errorf("AwesomeGitLabPath = %q, want %q saved after creation", settings.AwesomeGitLabPath, bareURL)
	}

	out := runGitCmdOutput(t, bareDir, "log", "--oneline")
	if out == "" {
		t.Error("awesome mirror target has no commits after syncAwesomePage")
	}
}

// The Awesome page is rebuilt right away when a project is removed, its backup
// is turned off, or its tags change, not only after the next successful sync.
func TestAwesomePageRebuiltOnProjectAndTagChanges(t *testing.T) {
	setAwesomeDebounce(t, 20*time.Millisecond)
	s := newTestStore(t)
	oldStore := store
	store = s
	defer func() { store = oldStore }()

	userID, _ := newTestAuth(t, s)
	keep, _ := s.AddRepo(userID, Project{Name: "keepme", Platform: "github", RepoURL: "https://github.com/o/keepme"})
	gone, _ := s.AddRepo(userID, Project{Name: "goneproj", Platform: "github", RepoURL: "https://github.com/o/goneproj"})
	off, _ := s.AddRepo(userID, Project{Name: "offproj", Platform: "github", RepoURL: "https://github.com/o/offproj"})

	bareDir := t.TempDir()
	runGitCmd(t, bareDir, "init", "--bare", "-b", "main")
	s.SaveGitLabSettings(userID, "https://gitlab.example.com", "tok", "")
	s.SetAwesomeConfig(userID, "awesome", true)
	s.SetAwesomeGitLabPath(userID, "file://"+bareDir) // already created: no GitLab API calls
	for _, id := range []string{keep, gone, off} {
		s.SetProjectGitLabSync(userID, id, true, "daily")
	}

	readme := func() string {
		out, _ := exec.Command("git", "-C", bareDir, "show", "main:README.md").Output()
		return string(out)
	}
	waitFor := func(what string, ok func(string) bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if ok(readme()) {
				return
			}
		}
		t.Fatalf("awesome README never %s; last:\n%s", what, readme())
	}
	call := func(h func(http.ResponseWriter, *http.Request, string), method, target, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(method, target, strings.NewReader(body)), userID)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", method, target, w.Code, w.Body.String())
		}
	}

	if err := s.syncAwesomePage(userID); err != nil {
		t.Fatalf("initial syncAwesomePage() = %v", err)
	}
	if r := readme(); !strings.Contains(r, "goneproj") || !strings.Contains(r, "offproj") {
		t.Fatalf("initial README missing projects:\n%s", r)
	}

	call(handleProjects, http.MethodDelete, "/api/projects?id="+gone, "")
	waitFor("dropped the deleted project", func(r string) bool { return !strings.Contains(r, "goneproj") })

	call(handleProjectGitLabSync, http.MethodPost, "/api/project-gitlab-sync", `{"repo_id":"`+off+`","enabled":false}`)
	waitFor("dropped the project with backup off", func(r string) bool { return !strings.Contains(r, "offproj") })

	call(handleProjectTags, http.MethodPost, "/api/project-tags", `{"repo_id":"`+keep+`","tags":["Emulator"]}`)
	waitFor("showed the new tag", func(r string) bool { return strings.Contains(r, "Emulator") })

	call(handleTags, http.MethodPost, "/api/tags", `{"tag":"Emulator","description":"Runs old consoles"}`)
	waitFor("showed the tag description", func(r string) bool { return strings.Contains(r, "Runs old consoles") })
}

func setAwesomeDebounce(t *testing.T, d time.Duration) {
	old := awesomeDebounce
	awesomeDebounce = d
	t.Cleanup(func() { awesomeDebounce = old })
}

// A burst of tag edits inside the debounce window is pushed once, with the final state.
func TestAwesomePageTagBurstPushesOnce(t *testing.T) {
	setAwesomeDebounce(t, 300*time.Millisecond)
	s := newTestStore(t)
	oldStore := store
	store = s
	defer func() { store = oldStore }()

	userID, _ := newTestAuth(t, s)
	repoID, _ := s.AddRepo(userID, Project{Name: "proj", Platform: "github", RepoURL: "https://github.com/o/proj"})
	bareDir := t.TempDir()
	runGitCmd(t, bareDir, "init", "--bare", "-b", "main")
	runGitCmd(t, bareDir, "config", "core.logAllRefUpdates", "always") // one reflog line per push
	s.SaveGitLabSettings(userID, "https://gitlab.example.com", "tok", "")
	s.SetAwesomeConfig(userID, "awesome", true)
	s.SetAwesomeGitLabPath(userID, "file://"+bareDir)
	s.SetProjectGitLabSync(userID, repoID, true, "daily")

	pushes := func() int {
		out, _ := exec.Command("git", "-C", bareDir, "reflog", "show", "main").Output()
		return strings.Count(string(out), "\n")
	}

	for _, tag := range []string{"a", "b", "c", "d", "final"} {
		w := httptest.NewRecorder()
		body := `{"repo_id":"` + repoID + `","tags":["` + tag + `"]}`
		handleProjectTags(w, httptest.NewRequest(http.MethodPost, "/api/project-tags", strings.NewReader(body)), userID)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /api/project-tags = %d %s", w.Code, w.Body.String())
		}
	}
	if n := pushes(); n != 0 {
		t.Fatalf("pushed %d times during the burst, want 0 until the debounce expires", n)
	}
	for deadline := time.Now().Add(10 * time.Second); pushes() == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(3 * awesomeDebounce) // room for any stray extra push
	if n := pushes(); n != 1 {
		t.Fatalf("pushes = %d, want 1", n)
	}
	out, _ := exec.Command("git", "-C", bareDir, "show", "main:README.md").Output()
	if !strings.Contains(string(out), "final") || strings.Contains(string(out), "## a") {
		t.Errorf("README does not carry only the final tag:\n%s", out)
	}
}

func TestHandleGitLabAwesomeGenerate(t *testing.T) {
	s := newTestStore(t)
	oldStore := store
	store = s
	defer func() { store = oldStore }()

	userID, _ := newTestAuth(t, s)
	repoID, _ := s.AddRepo(userID, Project{Name: "genproj", Platform: "github", RepoURL: "https://github.com/o/genproj"})
	post := func(method string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handleGitLabAwesomeGenerate(w, httptest.NewRequest(method, "/api/gitlab-settings/awesome/generate", nil), userID)
		return w
	}

	if w := post(http.MethodGet); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", w.Code)
	}
	if w := post(http.MethodPost); w.Code != http.StatusBadRequest {
		t.Errorf("POST with Awesome page off = %d, want 400", w.Code)
	}

	bareDir := t.TempDir()
	runGitCmd(t, bareDir, "init", "--bare", "-b", "main")
	s.SaveGitLabSettings(userID, "https://gitlab.example.com", "tok", "")
	s.SetAwesomeConfig(userID, "awesome", true)
	s.SetAwesomeGitLabPath(userID, "file://"+bareDir)
	s.SetProjectGitLabSync(userID, repoID, true, "daily")
	s.db.Exec("UPDATE repos SET description = ? WHERE id = ?", "makes things", repoID)

	if w := post(http.MethodPost); w.Code != http.StatusOK {
		t.Fatalf("POST = %d %s, want 200", w.Code, w.Body.String())
	}
	// Synchronous: the page is already pushed when the request returns.
	if out := runGitCmdOutput(t, bareDir, "show", "main:README.md"); !strings.Contains(out, "[genproj](https://github.com/o/genproj) - Makes things.") {
		t.Errorf("README after generate is missing the project:\n%s", out)
	}
}

// The page follows the usual awesome-list layout: badge, blockquote, Contents
// linking to each section, and "- [Name](url) - Description." entries.
func TestBuildAwesomeReadmeAwesomeListFormat(t *testing.T) {
	targets := []GitLabSyncTarget{
		{RepoID: "1", RepoName: "retroarch", RepoURL: "https://x/retroarch", Platform: "github", Description: "  cross-platform\nfrontend for emulators "},
		{RepoID: "2", RepoName: "Jellyfin", RepoURL: "https://x/jellyfin", Platform: "github", Description: "The Free Software Media System!"},
		{RepoID: "3", RepoName: "nodesc", RepoURL: "https://x/nodesc", Platform: "github"},
	}
	tags := map[string][]string{"1": {"Emulators & Games"}, "2": {"Contents"}}
	out := buildAwesomeReadme(targets, tags, nil)

	for _, want := range []string{
		"# Awesome Repos [![Awesome](https://awesome.re/badge.svg)](https://awesome.re)\n\n> ",
		"## Contents\n\n- [Contents](#contents-1)\n- [Emulators & Games](#emulators-games)\n- [Other](#other)\n",
		"- [retroarch](https://x/retroarch) - Cross-platform frontend for emulators.\n",
		"- [Jellyfin](https://x/jellyfin) - The Free Software Media System!\n",
		"- [nodesc](https://x/nodesc)\n",
		"Do not edit by hand",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

