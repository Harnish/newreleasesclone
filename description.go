package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
)

const (
	maxDescription     = 500
	descriptionRecheck = 24 * time.Hour // GitHub's unauthenticated limit is 60 requests/hour, so don't ask every refresh
)

// fetchJSONField GETs rawURL and, on a 200, decodes the JSON body into out.
// Returns the HTTP status, 0 when the request itself failed.
func fetchJSONField(rawURL string, out any) int {
	resp, err := fetch(rawURL, maxBody)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

// fetchDescription returns the upstream project description, or "" when the
// platform has none or the lookup failed, and whether the repo is archived
// (nil when unknown: not GitHub/GitLab, or the lookup failed), and the lookup's
// HTTP status (0 when unknown, e.g. a network error or a Helm repo index).
func fetchDescription(p Project) (string, *bool, int) {
	status := 0
	var d struct {
		Description string `json:"description"`
		Archived    *bool  `json:"archived"`
	}
	switch p.Platform {
	case "github":
		path := strings.TrimSuffix(strings.TrimPrefix(p.RepoURL, "https://github.com/"), ".git")
		status = fetchJSONField("https://api.github.com/repos/"+path, &d)
	case "gitlab":
		path := strings.TrimSuffix(strings.TrimPrefix(p.RepoURL, "https://gitlab.com/"), ".git")
		status = fetchJSONField("https://gitlab.com/api/v4/projects/"+strings.ReplaceAll(path, "/", "%2F"), &d)
	case "npm":
		status = fetchJSONField(fmt.Sprintf("%s/%s/latest", npmRegistryURL, npmPackageName(p)), &d)
	case "pypi":
		var info struct {
			Info struct {
				Summary string `json:"summary"`
			} `json:"info"`
		}
		status = fetchJSONField(fmt.Sprintf("%s/pypi/%s/json", pypiBaseURL, url.PathEscape(p.Name)), &info)
		d.Description = info.Info.Summary
	case "docker":
		status = fetchJSONField("https://hub.docker.com/v2/repositories/"+dockerRepo(p), &d)
	case "helm-artifacthub":
		path := strings.TrimPrefix(strings.TrimSuffix(p.RepoURL, "/"), "https://artifacthub.io/packages/helm/")
		status = fetchJSONField(artifacthubBaseURL+"/api/v1/packages/helm/"+path, &d)
	case "helm-repo":
		for _, e := range helmRepoEntries(p) {
			if e.Description != "" {
				d.Description = e.Description
				break
			}
		}
	}
	return truncate(strings.TrimSpace(d.Description), maxDescription), d.Archived, status
}

func (s *Store) descriptionStale(repoID string) bool {
	var checked int64
	err := s.db.QueryRow("SELECT description_checked_at FROM repos WHERE id = ?", repoID).Scan(&checked)
	return err == nil && time.Since(time.Unix(checked, 0)) > descriptionRecheck
}

// refreshDescription looks up and stores p's description and archived flag if
// due, and marks p gone when upstream answers 404 (cleared on a 200 or a
// successful release refresh). A failed lookup keeps the old values but still
// counts as a check.
func (s *Store) refreshDescription(p Project) {
	if !s.descriptionStale(p.ID) {
		return
	}
	desc, archived, status := fetchDescription(p)
	if status == 200 || status == 404 {
		if _, err := s.db.Exec("UPDATE repos SET gone = ? WHERE id = ?", boolInt(status == 404), p.ID); err != nil {
			log.Printf("⚠ Failed to save gone flag for %s: %v", p.Name, err)
		} else if status == 404 {
			log.Printf("⚠ %s no longer exists upstream (404); automatic refreshes disabled", p.Name)
		}
	}
	if archived != nil {
		if _, err := s.db.Exec("UPDATE repos SET archived = ? WHERE id = ?", boolInt(*archived), p.ID); err != nil {
			log.Printf("⚠ Failed to save archived flag for %s: %v", p.Name, err)
		} else if *archived {
			log.Printf("ℹ %s is archived upstream; automatic refreshes disabled", p.Name)
		}
	}
	var err error
	if desc == "" {
		_, err = s.db.Exec("UPDATE repos SET description_checked_at = ? WHERE id = ?", time.Now().Unix(), p.ID)
	} else {
		_, err = s.db.Exec("UPDATE repos SET description = ?, description_checked_at = ? WHERE id = ?", desc, time.Now().Unix(), p.ID)
	}
	if err != nil {
		log.Printf("⚠ Failed to save description for %s: %v", p.Name, err)
	}
}
