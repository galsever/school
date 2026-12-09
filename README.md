# School

Personal school hub for HTL Spengergasse at **https://school.galsever.com** (tailnet only, Pocket ID login): a fast Microsoft Teams client (chats, channels, meeting chats, teams, assignments), the school mail, the WebUntis absences with own reasons per day, the Entschuldigung PDF and attendance per subject (the former excuses app), the school Moodle (courses, files, assignments with hand-in, grades) and the digi4school books (reader, full text search). One MCP endpoint at `/api/mcp` for all of it, plus WebUntis timetable, exams and homework (docs/API.md).

- Server: Python 3.12, FastAPI, httpx (`server/`, live). Go port in `server-go/` (same routes, MCP tools and DATA_DIR, MCP login through mcpkit and Pocket ID), built by `Dockerfile.go`; see *Go server* below. Talks to Microsoft, WebUntis, Moodle and digi4school directly, no browser, no app registration.
- Website: React 19, TypeScript, Tailwind, shadcn/ui, TanStack Router / Query (same stack as earworm). Contract: [docs/API.md](docs/API.md).
- Android app: planned, native Kotlin like earworm, same API.

## What it does

| Tab | What you get |
|---|---|
| Chats | 1:1 and group chats, meeting chats: read, send, unread state, desktop notifications, images full screen on click |
| Teams | class teams with their channels, posts and files (Office files open as PDF), class assignments next to the main channel |
| Assignments | all assignments by due date, instructions, material, own work: upload, turn in, undo |
| Mail | school Outlook: inbox, sent, archive, search, conversations shown like a chat, mails in their own look (darkened), reply, reply all, forward and new mail with formatting and attachments. Details: [docs/MAIL.md](docs/MAIL.md) |
| Absences | WebUntis absences with own reasons per day, the Entschuldigung PDF, attendance per subject. Details: [docs/ABSENCES.md](docs/ABSENCES.md) |
| Moodle | courses shaped like Moodle (files open in one click), search over all courses, assignments with hand-in, grades, choices with voting, publications with upload. Details: [docs/MOODLE.md](docs/MOODLE.md) |
| Books | the digi4school shelf; a book downloads when opened, then reads as one long scroll with selectable text, contents and search (in the book and over all books). Details: [docs/BOOKS.md](docs/BOOKS.md) |
| Settings | Microsoft account, WebUntis login, Moodle login, digi4school login, notifications |

**Own names and hiding (Teams tab).** Right click a team or channel (long press on the phone): *Rename* gives it your own display name, *Hide* moves it into the folded *Hidden* group at the bottom of the list (*Show* brings it back).
- The name is used everywhere: teams list, channel header, class name in assignments, notifications, MCP tools. Search finds both your name and Microsoft's. An empty name puts Microsoft's back.
- Hidden also means muted: never unread, no notification. Assignments of a hidden class stay in the Assignments tab.
- Stored on the server (`/data/prefs.json`), so every device shows the same. Microsoft never sees it.

## Data

Everything the app keeps is in the `data` volume (`/data`):

| File | What |
|---|---|
| `tokens.json` | Microsoft refresh token of the school account: treat it like a password |
| `prefs.json` | own display names and hidden flags: `{names: {id: name}, hidden: [id]}`, keys are team ids and channel ids |
| `untis.json` | WebUntis login (0600) |
| `absences.db` | SQLite: the raw WebUntis pull, own reasons per day, subject groups |
| `moodle.json`, `moodle-token.json` | Moodle login (0600) and the web service token it got |
| `digi4school.json`, `digi4school-state.json` | digi4school login (0600), blocked mark |
| `books/` | downloaded books (`<id>/meta.json`, `p/<n>.svg`, `cover.jpg`) and `books.db` (text, full text index) |
| `moodle-uploads/` | files on their way into a Moodle submission or publication, removed after an hour |
| `mcp-token` | bearer token of the MCP endpoint (the Go server keeps it as legacy token for calbot) |
| `session-secret`, `app-password` | only used with `APP_AUTH=password` |

## Microsoft sign-in

Once, in the app under `/connect`: a device code you enter on microsoft.com/devicelogin with the school account. The server signs in as the official Teams public client (`1fec8e78-bce4-4aaf-ab1b-5451cc387264`), so the school tenant needs no consent. One refresh token (`/data/tokens.json`, 0600) is exchanged per resource:

| Resource | Used for |
|---|---|
| `api.spaces.skype.com` -> authsvc skype token | chat service: chats, channels, meeting chats, send, read state |
| `graph.microsoft.com` | me, people names, joined teams and channels, files, mail (Mail.ReadWrite and Mail.Send are in the Teams client's token) |
| same Graph token on `assignments.onenote.com/api/v1.0/edu` | assignments and submissions (Graph's own `/education` is refused for this client) |

## WebUntis

The login (server, school, user, password, place for the letter) is entered once under Settings and checked once at WebUntis before it is stored (`/data/untis.json`, 0600). School is the WebUntis login name (`spengergasse`); the real name or an empty field is looked up. Each sync is one login, the whole school year, and a logout; data older than 30 minutes is pulled when the Absences page or an MCP tool asks. A rejected login blocks all syncing until the login is changed: the school locks accounts, so nothing retries. The raw pull, the own reasons per day and the subject groups live in `/data/absences.db` (SQLite). How a pull works, how days and attendance are counted, the letter, the MCP tools and how to test without WebUntis: [docs/ABSENCES.md](docs/ABSENCES.md).

## Moodle

Courses, files, assignments with hand-in, grades, choices and publications, through the Moodle app's web service with the login from Settings (publications through the website, they have no API). Everything about it: [docs/MOODLE.md](docs/MOODLE.md).

## Books

The digi4school books: reader, contents, full text search, MCP `books_*`. The text comes from the book's own `assets/content.xml`, no OCR. Everything about it: [docs/BOOKS.md](docs/BOOKS.md).

## How it runs

- Home server `ghs`, Docker Compose project `school`, deployed by doco-cd (every commit on `main` goes live within about a minute).
- `school.galsever.com` is a personal-infra app (`apps/school-hub`): relay in k3s behind the tailnet gateway and the Pocket ID gate, forwarding to `ghs:8788`. The app has no own login (`APP_AUTH=none`). The old name teams.galsever.com still reaches it: pages redirect, API and MCP calls are answered.

## Develop

```
python3 -m venv .venv && .venv/bin/pip install -r server/requirements.txt
cd server && DATA_DIR=../data APP_AUTH=none SECURE_COOKIES=0 ../.venv/bin/uvicorn school.main:app
cd server && ../.venv/bin/python -m pytest tests
cd web && npm install && npm run dev   # proxies /api to 127.0.0.1:8000
```

`npm run build` (in `web/`) must pass before a push. It is the real school account: never test send, reply, turn-in or delete without asking. Reading is safe; for mail use `mail.get_mail(id, mark_read=False)` so nothing gets marked read. How to test the mail view without a browser: [docs/MAIL.md](docs/MAIL.md).

## Go server

`server-go/` is a drop-in replacement of `server/`: same routes and JSON shapes (docs/API.md), same MCP tools (names,
descriptions, input schemas, answers), same files in `/data`, so a switch and a rollback need no data change.

- Layout: `cmd/school` (main), `internal/core` (config, errors, Python style JSON, tool type, signed links, upload store,
  PDF text: parsed in a child process `school pdftext` with a 256 MB data limit, 20 s kill, capped output and at most
  2 at once), `internal/app` (routes, app login, canonical host, website, MCP), `internal/teams` (Microsoft login, chats,
  teams, files, assignments, mail), `internal/prefs`, `internal/absences` (WebUntis, absences, letter, timetable),
  `internal/moodle`, `internal/books`.
- MCP at `/api/mcp` through mcpkit: OAuth access tokens of Pocket ID for `MCPKIT_RESOURCE` (default
  `https://school.galsever.com/api/mcp`), issuer `MCPKIT_ISSUER` (default `https://auth.srino.net`), group `MCPKIT_GROUPS`
  (default `personal`); the old token in `/data/mcp-token` still works as legacy token (calbot). Read tools are marked
  read only, writes Write, sends, submits, turn in, votes and removals Destructive.
- Dependencies are vendored (`server-go/vendor`, mcpkit is in a private repo), so `docker build -f Dockerfile.go .` needs
  no GitHub token. The image is distroless, runs as uid 1000 like the Python one, `HEALTHCHECK` is `/app/school healthcheck`.
- Develop: `cd server-go && DATA_DIR=../data APP_AUTH=none SECURE_COOKIES=0 PORT=8000 go run ./cmd/school`; tests
  `go test ./...` (fakes only, never the real accounts). `internal/app/testdata/python-tools.json` is the Python
  `tools/list`: `TestToolsMatchPython` checks the Go tools against it.
- Switch: in `compose.yaml` set `build: {context: ., dockerfile: Dockerfile.go}` (env stays: `APP_AUTH`, `CANONICAL_HOST`;
  the MCPKIT_* defaults fit). Pocket ID needs an API resource for `https://school.galsever.com/api/mcp` and the MCP
  route in personal-infra (`apps/school-hub/mcp-route.yaml`) must pass `/.well-known/oauth-protected-resource/api/mcp`
  too. Rollback: the Python Dockerfile again, `/data` is untouched.
