# Release Tracker

Track software releases across GitHub, GitLab, NPM, PyPI, Docker Hub, and Helm charts. Multi-user with shared release data.

## Screenshots

Demo data from a throwaway instance.

![Landing page for signed-out visitors: headline, supported platforms, sample releases, sign-in card and feature cards](docs/screenshots/landing.jpg)

![Project list with tag filters, platform badges and recent versions](docs/screenshots/projects.jpg)

| Project detail | Account settings |
|---|---|
| ![Project popup with description and last 10 versions](docs/screenshots/project-detail.jpg) | ![Account settings grouped into Email & feeds, GitLab backup, Tags and Import, each with a status line](docs/screenshots/account-settings.jpg) |

## Features

- **Account settings**: ⚙ in the header opens four collapsible groups (Email & feeds, GitLab backup, Tags, Import); each header shows its current state, and the open/closed choice is remembered per browser
- **Import from newreleases.io**: Account Settings → paste an API key to bring over your GitHub, GitLab, npm, PyPI and Docker Hub projects
- **Multi-platform**: GitHub, GitLab, NPM, PyPI, Docker Hub, Helm (Artifact Hub & custom repos)
- **User accounts**: Register/login with session-based auth; each user tracks their own set of projects
- **Shared release data**: Two users adding the same repo share one set of fetched releases
- **Project detail**: click a project name to see its upstream description and last 10 versions with dates, prerelease badges and release notes in a popup
- **Build info**: the running build's commit SHA is shown in the bottom-right corner (set via the `GIT_SHA` build arg; `docker-compose` reads it from your environment, e.g. `GIT_SHA=$(git rev-parse --short HEAD) docker-compose up --build`)
- **Prereleases**: Alpha/beta/rc versions are detected per platform and hidden by default. Turn on "Include prereleases" in a project's settings panel to see them (marked `pre`) and get notified about them. Webhook payloads include a `prerelease` flag per release. npm and PyPI keep the 10 newest stable releases plus the 5 newest prereleases, ordered by publish date. Detection uses the platform's own flag where there is one (GitHub, GitLab, Artifact Hub) and a version-string heuristic for npm, PyPI, Docker and Helm repos
- **Project icons**: GitHub owner avatars, GitLab project avatars, Artifact Hub logos and Helm chart icons appear next to project names; npm, PyPI and Docker projects get a letter badge. Icons are downloaded and cached by the server (re-checked weekly) and served from `/api/icon`, so your browser never contacts GitHub or other third parties for them
- **Sorting**: Order projects by latest release (default), date added, or name; the choice is remembered in your browser and applies across pages
- **Pagination**: 10, 20 or 50 projects per page; projects with no visible releases yet still get a card
- **Platform links**: the platform badge (GITHUB, NPM, …) next to a project name opens the project on that platform
- **Smart add form**: Platform-aware input (e.g. `owner/repo` for GitHub, package name for npm); "Other" option auto-detects platform from any pasted URL
- **Browser push notifications**: Click 🔔 in the header, or use the "Push notifications" switch under Account settings → Email & feeds, to subscribe this browser; notifications fire when a new release is detected on any tracked repo
- **Email notifications**: Opt-in per project — a daily digest of the previous day's releases, and/or an immediate plain-text email the moment a new release is detected (requires SMTP configured and a verified email)
- **Webhooks**: Per-project outbound webhooks with optional HMAC-SHA256 signing; managed inline from the Projects tab. Delivery uses the same SSRF guard as GitLab sync (private/loopback addresses refused, redirects not followed)
- **GitLab token check**: if GitLab stops accepting your saved token (expired or revoked), a banner links straight to the token page on your own GitLab server; it clears when you save a new token or a sync succeeds
- **Name filter**: type in the "Filter by name" box above the list to show only projects whose name contains that text (case-insensitive); works together with the tag chips
- **Tags**: label projects with tags of your own (e.g. "Emulator", "Self hosted") when adding a project (comma-separated) or later from its settings panel; filter the list by tag with the chips above it, describe each tag in Account settings, and the generated Awesome page groups projects by tag with those descriptions
- **GitLab sync**: Register your own GitLab instance + API token (Account Settings), then opt any GitHub/GitLab project into a daily/weekly/monthly mirror push, from its settings or right in the Add Project form (collapsed "GitLab sync" section). The `[BACKUP]` link on a project shows when its last successful backup finished. Optional "Awesome" README in the usual awesome-list layout (badge, Contents, `- [Name](url) - Description.` entries linking each project's GitLab backup (upstream until its first sync) with its upstream description; grouped by tag, or by platform when you have no tags), auto-generated and pushed to a GitLab project under your namespace; it is rebuilt after each successful backup and 10 seconds after you delete a project, turn its backup off, or change tags or tag descriptions (changes made close together are pushed once); the "Generate page" button under the Awesome repo name rebuilds it on demand. An optional GitHub token (Account Settings) is used when cloning GitHub repos for the mirror, so private repos work. The Account panel's "GitLab sync queue" lists every sync-enabled project with its status and, only while it is failing, the last sync error (a one-line summary that expands to the full text)
- **Auto-refresh**: A background checker wakes at random times averaging every `REFRESH_TICK` (5 min) and checks each repo whose last check is older than `REFRESH_INTERVAL` (1 h), one at a time, whether or not anyone has the page open. A failed check counts too, so a repo is not retried before the interval is up unless you press ↻ on it (GitHub/GitLab repos archived upstream are marked `archived`, and repos/packages that now 404 upstream are marked `removed`; both are skipped, refresh them by hand); the Releases view polls every 5 minutes (and when the tab regains focus) and picks up new releases without a reload
- **Reload after an upgrade**: the same poll compares the server's build with the one the open page came from and reloads the page when a new build has been deployed (it waits while a settings panel or dialog is open)
- **Full release notes**: GitHub/GitLab release bodies captured and expandable in the UI
- **Accessible UI**: keyboard focus rings, screen-reader labels, AA-contrast text, touch-friendly controls on phones
- **SQLite persistence**: All data stored in `data/newreleases.db`

## Running

```bash
go build -o newreleases .
./newreleases
# → http://localhost:8080
```

Visitors who are not signed in see a landing page (what it tracks, how it notifies, the main features) with the sign-in / create-account card beside it. Register an account on first visit, then add projects to track. On screens 1100px or wider the Add Project form sits in a permanent column beside the project list; on narrower screens it slides in from the right.

### Environment Variables

| Variable | Purpose |
|----------|---------|
| `GITLAB_ALLOWED_HOSTS` | Comma-separated hostnames exempt from the outbound SSRF guard. The guard applies to GitLab sync (`gitlab_url`), webhook URLs and Helm repo URLs, none of which may normally resolve to a private/loopback/link-local/CGNAT address. Set this if your own GitLab instance, webhook receiver or Helm repo resolves to a private IP from where newreleases runs — e.g. split-horizon DNS, or a Kubernetes service name/ClusterIP when both run in the same cluster. Example: `GITLAB_ALLOWED_HOSTS=gitlab.example.internal,gitlab.default.svc.cluster.local`. Operator-set only — not exposed to end users. |
| `SMTP_HOST`, `SMTP_USER`, `SMTP_PASS` | All three turn on email (verification, daily digest, immediate release emails). `SMTP_USERNAME` and `SMTP_PASSWORD` also work. Optional: `SMTP_PORT` (default `587`, STARTTLS; `465` uses implicit TLS) and `SMTP_FROM` or `FROM_EMAIL` (default: the SMTP user). |
| `GITHUB_TOKEN` | Token sent with GitHub API requests (release checks, description/archived/removed lookups) so they get GitHub's 5,000 requests/hour instead of 60. Without it, past roughly 40 GitHub projects checks start failing with 403. **Use a token that can't read private repos**: a fine-grained token with "Public repositories (read-only)" access and no permissions, or a classic token with no scopes. Any user of the server can add a repo by URL, so a token with private access would show them that repo's releases. Sent only to `https://api.github.com`. Unset by default. |
| `REFRESH_INTERVAL` | How long after its last check (successful or not) a repo is checked again by the background checker. Go duration, at least `1m`. Default `1h`. Example: `REFRESH_INTERVAL=6h`. The ↻ button on a project always checks right away. |
| `REFRESH_TICK` | Average time between background checker passes; each pass waits a random 50–150% of it. Go duration, at least `1m`. Default `5m`. |
| `TRUSTED_PROXY_CIDRS` | Comma-separated CIDRs of your reverse proxy/ingress. Login/register rate limits key on the rightmost `X-Forwarded-For` entry (assumes one proxy hop) only when the connection comes from one of these; otherwise the connection address is used. Unset by default. Behind a proxy without it, every user shares the proxy's IP and its limits. Example: `TRUSTED_PROXY_CIDRS=10.42.0.0/16`. |

## Adding Projects

Select a platform, enter the identifier, and a display name is auto-filled:

| Platform              | Enter                        | Example                                                         |
|-----------------------|------------------------------|-----------------------------------------------------------------|
| GitHub                | `owner/repo`                 | `kubernetes/kubernetes`                                         |
| GitLab                | `owner/repo`                 | `gitlab-org/gitlab`                                             |
| NPM                   | package name                 | `react`                                                         |
| PyPI                  | package name                 | `requests`                                                      |
| Docker Hub            | image name                   | `nginx` or `user/image`                                         |
| Helm (Artifact Hub)   | Artifact Hub chart URL       | `https://artifacthub.io/packages/helm/bitnami/redis`            |
| Helm (Repo)           | repo base URL + chart name   | URL: `https://charts.bitnami.com/bitnami`, Name: `redis`        |
| Other / Custom URL    | paste any supported URL      | `https://github.com/owner/repo` — platform auto-detected        |

Full URLs are also accepted for GitHub and GitLab in their dedicated fields. The "Other" option accepts any URL from a supported platform and detects it automatically.

### Helm notes

- **Artifact Hub**: paste the full chart page URL; chart name is auto-filled from the URL.
- **Helm Repo**: enter the repo's base URL (the `index.yaml` parent) and provide a display name matching the chart name. Fetches the latest 10 versions from `index.yaml`.

## API

All data endpoints require a valid session cookie (set by `/api/login` or `/api/register`).

| Method | Path | Description |
|--------|------|-------------|
| `POST` | `/api/register` | Create account |
| `POST` | `/api/login` | Sign in |
| `POST` | `/api/logout` | Sign out |
| `GET` | `/api/me` | Current user |
| `GET` | `/api/projects` | List tracked projects |
| `POST` | `/api/projects` | Add project `{name, platform, repo_url, tags?}`; `409` if you already track it |
| `DELETE` | `/api/projects?id=<id>` | Stop tracking a project |
| `GET` | `/api/releases` | All releases for tracked projects |
| `POST` | `/api/refresh?id=<id>` | Refresh a specific project |
| `GET` | `/api/refresh-check` | Trigger background refresh of stale repos |
| `GET` | `/api/webhooks?repo_id=<id>` | List webhooks for a project |
| `POST` | `/api/webhooks` | Add webhook `{repo_id, url, secret?}` |
| `DELETE` | `/api/webhooks?id=<id>` | Remove a webhook |
| `GET` | `/api/push/vapid-key` | VAPID public key for subscription |
| `POST` | `/api/push/subscribe` | Save push subscription `{endpoint, keys}` |
| `DELETE` | `/api/push/subscribe` | Remove push subscription `{endpoint}` |
| `GET` | `/api/gitlab-settings` | Current user's GitLab instance config (token omitted) |
| `POST` | `/api/gitlab-settings` | Save GitLab instance `{gitlab_url, gitlab_token}` |
| `POST` | `/api/gitlab-settings/awesome` | Enable/disable the Awesome page `{enabled, repo_name}` |
| `POST` | `/api/gitlab-settings/awesome/generate` | Rebuild and push the Awesome page now (400 if it is turned off) |
| `POST` | `/api/project-gitlab-sync` | Enable/disable GitLab sync for a project `{repo_id, enabled, frequency}` |
| `POST` | `/api/project-gitlab-sync/sync-now?repo_id=<id>` | Manually trigger a GitLab sync |
| `GET` | `/api/gitlab-sync-queue` | Sync-enabled projects with status, last/next sync and last error |
| `POST` | `/api/project-settings` | Per-project notification settings `{repo_id, push_enabled, email_immediate}` |
| `POST` | `/api/resend-verification` | Resend the email-verification message |
| `GET` / `POST` | `/api/account-settings` | Read / save account settings (e.g. `{page_size}`) |
| `POST` | `/api/project-tags` | Set a project's tags `{repo_id, tags}` |
| `GET` / `POST` | `/api/tags` | Tag descriptions |
| `GET` | `/api/icon?id=<id>` | Cached project icon |

## Development

```bash
go test -v ./...                          # all tests
go test -v -run TestStoreAddRepo ./...    # single test
go test -coverprofile=coverage.out ./... && go tool cover -html=coverage.out
golangci-lint run
```

## Docker / Buildah

```bash
docker build -t newreleases:latest .
docker run -p 8080:8080 -v newreleases-data:/app/data newreleases:latest

# Buildah/Podman (used in GitLab CI)
./build-podman.sh [<repo> <tag> <registry>]
```

## Kubernetes

```bash
kubectl apply -f k8s/newreleases.yaml
```

Uses a `local-path` PVC to persist `data/` across pod restarts.

## Architecture

| File | Responsibility |
|------|---------------|
| `main.go` | Route registration, server startup |
| `handlers.go` | HTTP handlers, `requireAuth` middleware |
| `store.go` | SQLite layer — users, sessions, repos, releases |
| `fetchers.go` | Per-platform release fetchers |
| `models.go` | `User`, `Project`, `Release`, `GitLabSettings`, `GitLabSyncTarget` structs |
| `ui.go` | `go:embed` wiring + `/static/` handler for the frontend |
| `web/` | Frontend source: `index.html`, `app.css`, `app.js` (embedded into the binary) |
| `gitlabclient.go` | GitLab REST v4 client (project create/lookup, authenticated push URL) |
| `gitmirror.go` | Cached bare mirror (`data/mirrors/<user>_<repo>.git`, incremental `git fetch --prune`, rebuilt if it won't update) + `push --mirror` primitives (`os/exec`) |
| `gitlabsync.go` | Per-project sync orchestration |
| `awesome.go` | Awesome-page README generation, grouped by platform |

**Schema (v2):** `users` → `sessions` → `user_repos` ↔ `repos` ← `releases`.  
Repos are deduped by `UNIQUE(platform, repo_url)` so shared repos are fetched once.

## CI/CD

- **GitHub Actions** (`.github/workflows/docker.yml`): test → build → push `ghcr.io` → Trivy scan
- **GitLab CI** (`.gitlab-ci.yml`): test → lint → Buildah build → push GitLab registry → Trivy scan → manual deploy stages
