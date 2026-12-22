# Contacts

[![Build](https://img.shields.io/github/actions/workflow/status/scottfridwin/docker-simple-contacts/build.yml?branch=main&label=build)](https://github.com/scottfridwin/docker-simple-contacts/actions/workflows/build.yml)
[![Release](https://img.shields.io/github/v/release/scottfridwin/docker-simple-contacts)](https://github.com/scottfridwin/docker-simple-contacts/releases/latest)
[![License](https://img.shields.io/github/license/scottfridwin/docker-simple-contacts)](LICENSE)

A self-hosted contact management system. It exposes a RESTful Go API backed by
PostgreSQL and ships an installable React PWA for managing contacts. The primary
deployment artifact is a set of container images.

> [!NOTE]
> **AI disclosure:** This project is built and maintained with substantial help
> from AI coding assistants (GitHub Copilot); nearly all of the code was written by
> AI. AI is used to write and modify the code, tests, documentation and CI
> configuration, and to manage the repository. Dependency updates are merged and
> released automatically, without human review, when the automated tests pass.
> Review the code and test it in your own environment before relying on it.

> v2 scope: a single `Person` entity with standard fields plus user-defined
> custom fields, full CRUD via API and UI, Authentik OIDC SSO, and two-way Google
> Contacts sync. Each account can access only its own contacts and the ones
> shared with it.

## Architecture

```mermaid
flowchart LR
  U[Browser / PWA] -->|/api/v1| RP[Reverse proxy]
  RP --> API["Go API (net/http + chi)"]
  API --> DB[(PostgreSQL)]
  RP --> FE["Static PWA (nginx)"]
```

- **Backend** — Go (`net/http` + [chi] router), [pgx] for PostgreSQL access,
  [golang-migrate] for schema migrations. Structured logging via `slog`.
- **Frontend** — React + Vite + TypeScript, installable PWA (no offline support
  in v1), served by nginx.
- **Database** — PostgreSQL, a single database with a `persons` table. Custom
  fields are stored in a `JSONB` column.
- **Delivery** — Docker images for backend and frontend; a deployment-oriented
  Docker Compose stack plus a local source-build override; GitHub Actions for
  CI and tagged releases.

[chi]: https://github.com/go-chi/chi
[pgx]: https://github.com/jackc/pgx
[golang-migrate]: https://github.com/golang-migrate/migrate

## Export contacts

Select **Export CSV** on the contacts page to download all active contacts you
own or that are shared with you, regardless of the current search or page.
The UTF-8 CSV opens in Excel and other spreadsheet applications. It contains one
row per contact, with numbered columns for repeated fields and relationships
visible to you, and columns for custom fields. Deleted contacts, photos and
internal sync metadata are not included. Favorite status is specific to the
viewer. Values that could be interpreted as spreadsheet formulas (including
phone numbers beginning with `+` or `-`) are prefixed with an apostrophe.
Digit-only values with leading zeros or more than 15 digits also receive this
prefix to reduce spreadsheet conversion. The prefix changes the exported text
and may appear in the spreadsheet. As with other CSV files, spreadsheet
applications may automatically convert dates and numbers.
Keep exported files private: they contain your contacts' personal information.

## Quickstart

### Option A — Dev container (recommended)

1. Open the repository in VS Code and choose **Reopen in Container**.
2. The container installs the Go toolchain, Node, linters, and migration
   tooling automatically (`.devcontainer/post-create.sh`).
3. Start the stack:

   ```bash
   cp .env.example .env
   make up
   ```

`make up` uses `docker-compose.dev.yml` on top of the default deployment stack
so backend and frontend changes are built from the local source tree. If
`secrets/db_password` does not exist yet, the Make target creates it from
`DB_PASSWORD` for local use.

### Option B — Docker Compose

```bash
cp .env.example .env
mkdir -p secrets
printf 'change-me\n' > secrets/db_password
docker compose up -d
```

The compose stack pulls published images by default:

- `ghcr.io/scottfridwin/contacts-backend:${CONTACTS_VERSION:-latest}`
- `ghcr.io/scottfridwin/contacts-frontend:${CONTACTS_VERSION:-latest}`

Override `CONTACTS_VERSION` in `.env` to pin a specific release such as
`v1.0.0` or `1.0.0`. You can also override `BACKEND_IMAGE` or
`FRONTEND_IMAGE` explicitly if you mirror the images elsewhere.

The default deployment compose file is hardened to run with explicit non-root
`user:` settings, `read_only: true`, targeted `tmpfs` mounts for writable paths,
and baseline `mem_limit` / `pids_limit` values for each service.

The frontend nginx proxy target is configured at container startup with
`API_UPSTREAM`, so deployments can point the frontend image at a differently
named backend service without rebuilding the image.

For local development without pulling published application images, use:

```bash
docker compose -f docker-compose.yml -f docker-compose.dev.yml up --build
```

Services:

- API: http://localhost:8080 (health at `/healthz`, readiness at `/readyz`)
- Frontend: http://localhost:5173
- PostgreSQL: localhost:5432

## Configuration reference

The backend is configured entirely through environment variables.

| Variable               | Default     | Description                                             |
| ---------------------- | ----------- | ------------------------------------------------------- |
| `PORT`                 | `8080`      | HTTP listen port.                                       |
| `LOG_LEVEL`            | `info`      | `debug`, `info`, `warn`, or `error`.                    |
| `ENV`                  | `production`| `production` → JSON logs; anything else → text logs.    |
| `DB_HOST`              | _(required)_| PostgreSQL host.                                        |
| `DB_PORT`              | `5432`      | PostgreSQL port.                                        |
| `DB_USER`              | _(required)_| PostgreSQL user.                                        |
| `DB_PASSWORD`          | —           | PostgreSQL password (see precedence below).             |
| `DB_PASSWORD_FILE`     | —           | Path to a file with the password (Docker secrets).      |
| `DB_PASSWORD_SECRET_FILE` | `./secrets/db_password` | Host path for the Compose-mounted Docker secret. |
| `DB_NAME`              | `postgres`  | Database name.                                          |
| `DB_SSLMODE`           | `disable`   | `libpq` sslmode.                                        |
| `CORS_ALLOWED_ORIGINS` | dev origins | Comma-separated allow-list of browser origins.          |
| `PURGE_AFTER_DAYS`     | `30`        | Recycle-bin retention before soft-deleted rows purge.   |
| `AUTHENTIK_ISSUER`     | —           | Authentik OIDC issuer/discovery URL; enables SSO. Required unless `AUTH_DISABLED=true`. |
| `AUTH_DISABLED`        | `false`     | `true` runs **without login**: every request can read and change all data. Only for local development and tests; the backend refuses to start without Authentik unless this is set. |
| `AUTHENTIK_CLIENT_ID`  | —           | Authentik OAuth client ID.                              |
| `AUTHENTIK_CLIENT_SECRET_FILE` | —    | Docker secret file for the OAuth client secret.         |
| `AUTHENTIK_CLIENT_SECRET` | —        | Inline OAuth client secret fallback.                    |
| `AUTHENTIK_REDIRECT_URL` | —         | Backend callback URL (`/auth/callback`).                |
| `GOOGLE_CLIENT_ID`   | —           | Google OAuth client ID for contact sync.                 |
| `GOOGLE_CLIENT_ID_FILE` | —        | Docker secret file for Google OAuth client ID.           |
| `GOOGLE_CLIENT_SECRET` | —         | Google OAuth client secret for contact sync.             |
| `GOOGLE_CLIENT_SECRET_FILE` | —    | Docker secret file for Google OAuth client secret.       |
| `GOOGLE_REDIRECT_URL` | —          | Backend Google sync callback URL (`/api/v1/sync/google/callback`). |
| `GOOGLE_SYNC_DRY_RUN` | `false`     | When `true`, suppresses every write to Google (create/update/delete contacts, contact group create/modify) - reads are unaffected. For testing sync against a real account with zero risk of mutating it. |
| `GOOGLE_PHOTO_SYNC_ENABLED` | `false` | Enables Google photo import, upload, and deletion. Not recommended: photo sync can degrade images and cause sync loops. |
| `TOKEN_ENCRYPTION_KEY_FILE` | —    | Docker secret file with the key that encrypts stored Google OAuth tokens (AES-256-GCM). Required with Google sync. Create one with `openssl rand -base64 32` and keep it with your backups: without it, connected Google accounts must be reconnected. Existing plaintext tokens are encrypted on startup. |
| `TOKEN_ENCRYPTION_KEY` | —         | Inline token encryption key fallback (32 bytes as base64 or 64 hex characters). |
| `SESSION_SECRET_FILE`   | —           | Docker secret file containing a 32+ byte session key.   |
| `SESSION_SECRET`        | —           | Inline session key fallback.                            |
| `CONTACTS_VERSION`     | `latest`    | Tag used for both published application images.         |
| `BACKEND_IMAGE`        | GHCR image  | Optional override for the backend image repository.     |
| `FRONTEND_IMAGE`       | GHCR image  | Optional override for the frontend image repository.    |
| `APP_PUBLISH_PORT`     | `8080`      | Host port mapped to the backend container.              |
| `FRONTEND_PUBLISH_PORT`| `5173`      | Host port mapped to the frontend container.             |
| `POSTGRES_PUBLISH_PORT`| `5432`      | Host port mapped to PostgreSQL.                         |
| `API_UPSTREAM`         | `http://app:8080` | Runtime nginx upstream for `/api` proxying.          |
| `POSTGRES_UID` / `POSTGRES_GID` | `70` / `70` | UID/GID used for the PostgreSQL container.      |
| `APP_UID` / `APP_GID`  | `65532` / `65532` | UID/GID used for the backend container.          |
| `FRONTEND_UID` / `FRONTEND_GID` | `101` / `101` | UID/GID used for the frontend container.     |
| `POSTGRES_MEM_LIMIT`   | `512m`      | Memory limit for PostgreSQL.                            |
| `POSTGRES_PIDS_LIMIT`  | `256`       | PID limit for PostgreSQL.                               |
| `APP_MEM_LIMIT`        | `256m`      | Memory limit for the backend API.                       |
| `APP_PIDS_LIMIT`       | `128`       | PID limit for the backend API.                          |
| `FRONTEND_MEM_LIMIT`   | `128m`      | Memory limit for the frontend nginx container.          |
| `FRONTEND_PIDS_LIMIT`  | `64`        | PID limit for the frontend nginx container.             |

Google OAuth requests the `contacts`, `openid`, and `email` scopes. The
`openid`/`email` scopes are used only to identify which Google account is
connected (so more than one can be distinguished in the UI); they are not
used to read any other profile data.

Frontend build-time variable:

| Variable            | Default | Description                              |
| ------------------- | ------- | ---------------------------------------- |
| `VITE_API_BASE_URL` | `""`    | Base URL of the API (empty = same host). |

**Secret precedence:** if both `DB_PASSWORD_FILE` and `DB_PASSWORD` are set, the
file wins. In the default Compose deployment, Postgres and the backend both read
the password from the `db_password` Docker secret mounted from
`DB_PASSWORD_SECRET_FILE`. If neither is set, startup fails with an explicit
error. All logs go to stdout/stderr only — the container runtime owns log
collection.

### Authentik SSO

Set all Authentik and session variables to enable OIDC authorization-code login.
The application exposes `GET /auth/login`, `GET /auth/callback`, and
`POST /auth/logout`. Client and session secrets support Docker secret files,
which take precedence over inline values. Once enabled, unauthenticated API
requests receive `401`, and all Person reads and writes are scoped to the
authenticated Authentik subject.

## Data model

A `Person` has:

- `id` (server-generated UUID), `first_name` and `last_name` (optional;
  either `first_name` or `organization.name` must be non-blank)
- `middle_names` (optional ordered array of strings)
- `suffix` (optional name suffix, e.g. `Jr.`; not a general annotation field,
  retained as canonical data during Google sync)
- `display_name_override` and `annotation` (optional nullable strings, each
  at most 255 UTF-8 bytes). A non-blank override replaces the derived name for
  presentation without changing canonical names or appending the canonical
  suffix. Otherwise, a nickname plus last name takes precedence over first
  name plus last name plus suffix. Middle names are excluded from the default
  display name; organization name is used when there is no personal name.
  A non-blank annotation is appended in parentheses. Empty or whitespace-only
  inputs are stored as absent; non-blank values retain their original
  whitespace. PATCH omission preserves each field; `null` or whitespace-only
  input clears it.
- `display_name` (read-only effective presentation using the precedence above,
  with annotation appended in parentheses).
- `nickname`, `pronouns` (optional strings)
- `birthdate` (optional ISO-8601 date string, `YYYY-MM-DD`)
- `emails` (optional array of labeled entries, max 10: `{label, value}`, value
  must be a valid email address)
- `phone_numbers` (optional array of labeled entries, max 10: `{label,
  value}`, e.g. `{"label": "mobile", "value": "+1-555-0100"}`)
- `addresses` (optional array of structured entries, max 10: `{label, street,
  city, region, postal_code, country}`)
- `organization` (optional single object: `{name, title, department}`)
- `notes` (optional free-text string, max 4096 chars)
- To clear `nickname`, `pronouns`, `birthdate`, or `notes`, empty the field in
  the editor or send `null` in a PATCH request. Omitting it leaves it unchanged.
- `custom_fields` (JSONB map). New keys beginning with
  `contacts_name_presentation` or `real_`, plus the exact keys
  `contacts_sync_metadata`, `contacts_local_id`, `Pronouns`, and
  `contacts_pronouns`, are reserved for Google sync system fields; existing
  colliding local keys are preserved but cannot be exported.
- `labels` (optional array of freeform tag strings, max 25, 64 chars each -
  a CATEGORIES/tag-style feature, not a shared/renameable entity) - syncs
  bidirectionally with Google Contacts as contact group ("Label")
  membership (see the Google sync section below)
- `is_favorite` (boolean, default false, independent for each account) - starred contacts are shown in an
  always-visible Favorites section in the UI, separate from the main list's
  page/sort/search
- `is_owner` (read-only boolean) - `false` when the Person is shared with you
  by another account rather than owned by you
- `owner_display_name` (read-only, optional) - set only when `is_owner` is
  `false`, showing who shared the contact
- `created_at`, `updated_at`, `deleted_at` (soft delete)

For a business, enter its name in Company and leave the personal names blank.
Google sync uses its organization name; existing unlinked business contacts
are not automatically matched by name, so independently created copies can
remain separate.

Favorites are private to each account, including on shared contacts. Existing
favorites remain with their owners on upgrade; share recipients start with
those contacts unfavorited. Each account's favorites sync with the starred
group in its own connected Google accounts; an existing Google star may
therefore be imported after the upgrade.

**Custom fields policy:** any non-empty, printable key (case-sensitive, no
format requirement) up to 64 chars; scalar values of type string, number, or
boolean; max 64 fields; string value max 1024 chars. `null` values are
rejected — omit a field to remove it. Custom fields sync bidirectionally with
Google Contacts (see the Google sync section below).

**Relationships:** a `Person` can be related to another `Person` (or, if the
other person isn't in your contacts, just a free-text name) via one of five
fixed types: `parent`, `child`, `spouse`, `sibling`, `partner` (no custom
types). A single relationship is stored from the creating person's
perspective; the reverse side is computed automatically (e.g. "A is Parent of
B" also shows as "B is Child of A" without a second stored row - Spouse/
Sibling/Partner are symmetric). Manage relationships via `GET/POST
/persons/{id}/relationships` and `DELETE /persons/{id}/relationships/{relationshipId}`
(there is no update endpoint - delete and recreate to change a relationship's
type). Google sync only stores a relation as a free-text name with no link to
a real record; on import we link to an existing contact only when its display
name matches exactly and unambiguously, otherwise the relationship is kept as
name-only so the information isn't lost. When syncing a shared contact, a
relationship name matching a contact in the owner's account is imported only
if that same contact is accessible to the recipient; otherwise it is omitted
rather than exposed as a name-only relationship. Owners and share recipients
can manage relationships on contacts they can access; creating or viewing a
link to another contact requires access to both contacts.

**Delete behavior:** soft delete with recycle-bin semantics. Deleted records are
excluded from reads and permanently purged after `PURGE_AFTER_DAYS` (default 30)
by a background job. Restoring a contact queues sync; if its linked Google
contact was deleted, sync recreates it under a new Google record ID. Permanent
deletion and retention purge queue deletion of linked Google copies, including
copies in share recipients' accounts. Delivery is asynchronous and can fail;
failed jobs follow the normal retry policy. Older jobs containing the deleted
contact's data are removed, while the deletion job and remote links remain
available for retry; each remote link is removed after delivery.

**Sharing:** an owner can share an individual contact with another account by
exact email match (the recipient must have logged in at least once). The
recipient gets view and edit access to the same record (not a copy) - it
appears merged into their own list with a "Shared by ..." badge, and is
included in their own Google sync export. Deleting or restoring that contact
and managing its shares remain owner-only actions.
Recipients can manage relationships on shared contacts, but can link only to
other contacts they can access. A recipient can remove their own access at any
time without the owner's involvement. Deleting a shared contact in a
recipient's connected Google account also removes their share on the next
sync, without deleting the owner's contact or Google copy. The recipient's
sync links are removed; copies in any other connected Google accounts are not
deleted.
A later import of one of those copies can create a separate contact.
When the owner revokes a share, the recipient's sync links are removed without
deleting the recipient's existing Google copies.
A single contact can be shared with at most 50 accounts, and can
have at most 50 relationships recorded from its own perspective. Manage
shares via `GET/POST /persons/{id}/shares`, `DELETE
/persons/{id}/shares/{shareId}` (owner-only), and
`DELETE /persons/{id}/shares/mine` (recipient self-removal).

## API

- Base path: `/api/v1`
- Endpoints: `POST/GET /persons`, `GET/PATCH/DELETE /persons/{id}`, `GET /persons/deleted`,
  `POST /persons/{id}/restore`, and `DELETE /persons/{id}/permanent`
- Person updates may include `updated_at` as an optimistic-concurrency
  precondition. A stale value returns `409 Conflict` with the latest Person in
  `error.details.person`; clients should reload/review it instead of
  overwriting the newer record.
- Relationships: `GET/POST /persons/{id}/relationships`, `DELETE
  /persons/{id}/relationships/{relationshipId}` (available on owned or shared
  contacts; linked relationships require access to both contacts)
- Sharing: `GET/POST /persons/{id}/shares`, `DELETE /persons/{id}/shares/{shareId}`
  (owner-only), `DELETE /persons/{id}/shares/mine` (recipient self-removal)
- Rate limiting: share creation and login are limited per client IP (20/minute
  each) to slow down abuse; over the limit returns `429`.
- Sync account management: `GET/POST /sync-accounts`, `GET/PATCH/DELETE /sync-accounts/{id}`,
  `POST /sync-accounts/{id}/sync` (manual override: resets the cursor and
  triggers a full resync in the background; the UI's "Sync now" button
  uses this)
- Google sync OAuth: `GET /sync/google/begin`, `GET /sync/google/callback`
- Multiple Google accounts can be connected at once (via the sync drawer's
  "Add Google account" action); each connected account mirrors the full
  contact list both ways. Accounts are identified by the Google account's
  stable subject id and labeled in the UI with the connected email.
- `custom_fields` sync bidirectionally with Google Contacts as `userDefined`
  entries: the key is used verbatim as the Google label, values are
  stringified on export and type-sniffed (number/boolean/string) back on
  import. There's no distinction between a field added locally and one
  added directly in Google Contacts - both are treated the same, and a
  field added in any one connected Google account propagates to every
  other Google account (and the local record) that Person is linked to.
- `labels` sync bidirectionally with Google's own "Labels" (the
  `contactGroups` resource): a local label creates/reuses a same-named
  Google contact group and adds the contact to it; a group a contact
  belongs to in Google (other than system groups like `myContacts`)
  becomes a label locally. Starring a contact in Google Contacts (the
  `starred` system group) maps to `is_favorite`, and vice versa - no other
  system group is ever imported as a label. Removing a label only removes
  the group membership; the underlying Google group itself is never
  deleted. If a Google membership write fails after the contact write, sync
  retains a retry across restarts and protects local labels and the affected
  viewer's favorite from stale pulls. The local membership wins if the same
  membership is edited in Google while that retry is pending. Other Google
  contact edits remain eligible for import.
- Failed Google contact imports are retained for retry across restarts. Other
  contacts can continue syncing, and the account reports an error while
  imports remain unresolved. If Google no longer has a failed owned contact,
  an unchanged local copy is deleted; a local edit made after the failure is
  preserved and re-created in Google. For a shared contact, deletion in the
  recipient's Google account removes that recipient's share. While a failed
  import has not yet been linked, new exports to that account wait so they
  cannot create a duplicate; they resume when the import is resolved.
  Relationship reconciliation remains best-effort and is not included in
  these durable import retries.
- Frontend sync panel: connect Google and review sync status from the main app UI
- Public privacy policy: `GET /privacy`
- Public homepage purpose page: `GET /` remains readable without authentication and
  explains what the app does (required for Google OAuth verification)
- List defaults: page size 25 (max 100), default sort `last_name, first_name asc`,
  with a case-insensitive `search` across contact fields, including names,
  emails, phone numbers, addresses, organization, notes, custom fields, and
  labels. Search results include contacts owned by or shared with the current
  account. The API also supports the `first_name`, `last_name`, and `favorite`
  (boolean) filters; each name filter also matches `display_name_override`
  case-insensitively. The default sort still uses canonical names.
  Explicit `display_name` sorting uses the effective presentation.
- The recycle bin lists soft-deleted contacts and supports restoring or permanently
  deleting them before the retention purge.
- OpenAPI specification: [api/openapi.yaml](api/openapi.yaml) (validated in CI).

Google callback behavior:
- Google photo sync is disabled by default because it can degrade photos and
  cause repeated syncs. Photo uploads, downloads, and photo deletions are
  disabled; other contact fields and contact deletion continue syncing.
  Previously imported local photos
  remain available via `GET /api/v1/persons/{id}/photo`. The optional
  `GOOGLE_PHOTO_SYNC_ENABLED=true` setting restores the prior behavior but
  does not fix those issues. Changes made while disabled are not guaranteed
  to be reconciled automatically when it is re-enabled.
- Browser callback requests receive a human-friendly completion page and popup
  close flow.
- API clients requesting JSON receive JSON account data.

### Google name presentation

Google receives the effective `display_name` in its writable `givenName`
component; `middleName`, `familyName`, and `honorificSuffix` are left empty.
Google's native nickname and organization fields remain separately synced.
Readable `real_*` user-defined fields preserve canonical first/last names,
ordered middle names as JSON arrays (numbered fields only when needed to keep
each value within 1024 characters), suffix, display-name override, annotation,
and other human-readable name data. A single `contacts_sync_metadata` JSON
field carries `version`, `local_id`, `exported_display_name`, and `empty_fields`.
Nickname and organization remain in Google's native fields; pronouns use the
`Pronouns` label. Legacy chunked
`contacts_name_presentation` versions 1 and 2 and `contacts_pronouns` entries
remain readable and are replaced on the next write. Google-side visible-name
edits update the local Display Name override while retaining canonical names
and annotation. Successful imports acknowledge the edit and restore the
projection so later pulls do not replay it over a newer local override.

The display-name migration recomputes existing persisted names and clears all
Google sync cursors, causing each account's next sync to re-export the new
projection.

If the readable fields or legacy metadata are missing or invalid, a linked
contact's existing local name is preserved and the problem is logged.
Canonical-name recovery from Google alone is impossible without those fields.
Google-side suffix edits with
presentation metadata are ambiguous: the local suffix and annotation are
preserved and the ambiguity is logged. Existing local custom fields colliding
with reserved names are retained, but Google export fails explicitly until
those fields are removed via the API.

### Diagnosing Google sync issues

The backend logs sync activity as structured JSON to stdout
(`docker logs <backend-container>` / `docker compose logs app`). Look for:

- `"msg":"google sync starting"` / `"msg":"google sync finished"` — one pair
  per sync attempt, with `account_id` and (on finish) `remote_records_seen`.
  If `remote_records_seen` is `0`, the Google account genuinely has nothing
  new under "My Contacts" to import (a different Google account/browser tab
  is often the cause — Google's People API only reads "My Contacts", not
  "Other contacts").
- `"msg":"google sync fetched remote page"` — logged per page fetched from
  Google, with the `records` count returned by that page.
- `"msg":"google sync exported local contacts"` — logged once, only during
  the very first sync for an account, with the number of local contacts
  pushed up to Google.
- `"msg":"google sync failed"` (error level) — includes the underlying error;
  the same message is also shown as "Last error" under the account in the
  sync drawer.
- Expired Google sync tokens automatically trigger a full pull and obtain a
  fresh cursor. Accounts in an error state are retried periodically at their
  configured sync frequency; accounts requiring reconnection are not. Transient
  OAuth token-refresh failures are retried, while revoked credentials require
  reconnecting the Google account.
- If an initial export fails for an individual contact, other contacts are
  still attempted and the account reports an error so the full sync can be
  retried. Google ETag conflicts are reported rather than immediately
  overwriting a concurrent Google edit with the old payload.
- Jobs marked `superseded` are retained as history after queue recovery and are
  not retried; replacement jobs represent the remaining work.
- `"msg":"reconciling due sync account"` — logged each time the periodic
  reconciliation loop decides an account's configured frequency has elapsed
  and triggers another sync; if you never see this after the initial connect,
  periodic sync isn't running.

## Development commands

Run `make help` for the full list.

| Command                  | Description                                    |
| ------------------------ | ---------------------------------------------- |
| `make up` / `make down`  | Start / stop the local source-build stack.     |
| `make up-deploy`         | Start the published-image deployment stack.    |
| `make backend-test`      | Backend unit tests.                            |
| `make backend-cover`     | Backend tests with the 70% coverage gate.      |
| `make backend-integration` | Integration tests (needs `TEST_DATABASE_URL`). |
| `make backend-lint`      | Run `golangci-lint`.                            |
| `make backend-fmt`       | Format Go code.                                 |
| `make migrate-up`        | Apply migrations (uses `DATABASE_URL`).         |
| `make frontend-test`     | Frontend unit tests (Vitest).                   |
| `make frontend-lint`     | Lint the frontend (ESLint).                     |
| `make frontend-build`    | Production build.                               |
| `make e2e`               | Playwright create/edit end-to-end test.         |

## Testing

- **Backend:** unit tests for config, validation, and service logic; endpoint
  tests over the full router; PostgreSQL integration tests behind the
  `integration` build tag. CI enforces a 70% coverage minimum on the business
  packages (`config`, `httpapi`, `person`).
- **Frontend:** Vitest component and validation tests; a Playwright end-to-end
  create → edit flow.

Every pull request must pass four checks (`.github/workflows/build.yml`):
**Lint** (golangci-lint, `go vet`, ESLint, Prettier, OpenAPI), **Test** (backend
unit tests with the coverage gate, frontend unit tests and build),
**Integration** (migrations down and up again, PostgreSQL integration tests) and
**E2E** (Playwright against the stack built from source). Both images are also
built for `amd64` and `arm64`.

## Release process

Versioning follows [Semantic Versioning](https://semver.org/); both images share
one version.

1. **Every merge to `main`** publishes both images tagged `main` and
   `sha-<shortsha>`, with an SBOM, BuildKit provenance and a GitHub build
   provenance attestation:
   - `ghcr.io/scottfridwin/contacts-backend`
   - `ghcr.io/scottfridwin/contacts-frontend`
2. **Releases are automatic** when a merge changes anything under `backend/` or
   `frontend/` other than documentation and tests. The commit subject decides
   the version: `feat:` bumps the minor version, `<type>!:` or a
   `BREAKING CHANGE` footer bumps the major version, anything else (including
   Renovate updates) bumps the patch version. The release tags the images that
   were just published as `X.Y.Z`, `X.Y`, `X` and `latest` (no rebuild), and
   creates the git tag and a GitHub Release. To release manually, run the
   *Build, Test & Publish* workflow with a `release_tag` such as `v2.1.0`.

Trivy scans each new `main` image and the released `latest` images weekly;
findings appear under **Security → Code scanning**. Renovate keeps the Go and
npm dependencies, base images (pinned by digest) and GitHub Actions (pinned to
commit SHAs) up to date: updates wait 3 days, then merge automatically once the
checks pass. If an unattended run on `main` fails, an issue titled **CI failed
on main** is opened.

Releases up to 2.0.0 also had a `vX.Y.Z` image tag; from 2.0.1 on, use `X.Y.Z`.

## Security

See [SECURITY.md](SECURITY.md) for reporting vulnerabilities and verifying
images.

## License

[Apache-2.0](LICENSE). Commercial use is permitted.
