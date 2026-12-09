# API

All JSON unless noted. Errors: `{"error": code, "detail": text}`. JSON request bodies need `Content-Type: application/json` (Go server: anything else is a 400).

| Status | Code | Meaning |
|---|---|---|
| 400 | `bad_id`, `bad_url`, `bad_text`, `bad_mail`, `bad_file`, `upstream` | bad input; `upstream` = Microsoft refused the request as malformed (detail is Microsoft's message) |
| 401 | `login_required` | app password mode only |
| 404 | `upstream`, `not_found` | Microsoft does not know the id |
| 409 | `ms_not_connected` | sign in at `/connect` |
| 502 | `upstream` | any other Microsoft error |

The website does not retry 400, 401, 404 and 409. Types: `web/src/lib/types.ts`.

## Account

| Method | Path | Returns |
|---|---|---|
| GET | `/healthz` | `{ok: true}` |
| GET | `/api/auth/me` | `{authenticated}` (always true with `APP_AUTH=none`) |
| POST | `/api/auth/login`, `/api/auth/logout` | app password mode only |
| GET | `/api/app/handoff?state=` | Android login: hands the Pocket ID gate cookie to the app's own URL scheme (Go server: only on a navigation with `Sec-Fetch-Site: none` or `same-origin`, e.g. the app's Chrome tab; otherwise a page with one button that posts the form below) |
| POST | `/api/app/handoff` | Go server: form `state=`, same-origin only (Sec-Fetch-Site or Origin), then the same redirect |
| GET | `/api/ms/status` | `{connected: true, me}` or `{connected: false, device}` |
| POST | `/api/ms/device` | starts device login: `{state, userCode, url, expiresAt}` |
| GET | `/api/ms/device` | device login state: `pending`, `done`, `failed`, `expired` |
| POST | `/api/ms/logout` | forgets the refresh token |

## Chats and channels

| Method | Path | Returns |
|---|---|---|
| GET | `/api/chats` | `Chat[]` (chats, meeting chats, channels with activity), newest first. A channel carries the own display name; a hidden one is never `unread` |
| GET | `/api/chats/{id}/messages?cursor=` | `{messages: Message[] oldest first, cursor}`; cursor = next older page. A finished meeting recording comes as a message with one file of `type: "recording"` (SharePoint link, title with length); interim recording chunks and transcript notices are left out |
| POST | `/api/chats/{id}/messages` | `{text}` -> sends as HTML paragraphs |
| POST | `/api/chats/{id}/read` | `{messageId}` -> sets the read horizon |
| GET | `/api/media?url=` | a pasted image from a message (needs the skype token, so it goes through the server); Teams media hosts only |

## Teams, names, files

| Method | Path | Returns |
|---|---|---|
| GET | `/api/teams` | `Team[]` with channels, sorted by name (Microsoft's list is cached 10 min, names and hidden flags apply at once). A channel id opens with the chat routes |
| PUT | `/api/prefs/{id}` | own name and hidden flag of a team or channel, body `{name?, hidden?}`, 204 |
| GET | `/api/teams/{teamId}/channels/{channelId}/files` | the channel's folder: `{drive, id, name, webUrl, items}` |
| GET | `/api/drives/{drive}/items/{item}/children` | `{items}` of a subfolder, folders first |
| GET | `/api/drives/{drive}/items/{item}/view?download=` | the file itself: PDF, images, text, video, audio inline; Office files converted to PDF; the rest as download |
| GET | `/api/files/open?url=` | 302 to the SharePoint page of a Graph drive item (assignment material) |

Team and channel: `{id, name, original, hidden}`.
- `name` is the own display name when one is set, else Microsoft's. `original` is always Microsoft's (use it for logic such as finding the main channel `General` / `Allgemein`).
- `PUT /api/prefs/{id}`: `id` is a team id or a channel id. `name` empty or null puts Microsoft's name back (max 80 characters). `hidden: true` folds it away in the website and mutes it. Only the keys you send change.
- The own name also shows in `/api/chats` titles, `className` of assignments and the MCP tools. A hidden team hides and mutes all its channels.

## Assignments

| Method | Path | Returns |
|---|---|---|
| GET | `/api/assignments` | `Assignment[]` by due date; `done` = own submission submitted or returned |
| GET | `/api/assignments/{classId}/{id}` | assignment with instructions, resources and own submission |
| POST | `/api/assignments/{classId}/{id}/files?name=` | raw file body (max 250 MB) -> added to the own work |
| DELETE | `/api/assignments/{classId}/{id}/files/{rid}` | removes a file from the own work |
| POST | `/api/assignments/{classId}/{id}/turn-in`, `/undo-turn-in` | 204 |

`classId` is the team id.

## Mail (school Outlook, Graph with the same login)

| Method | Path | Returns |
|---|---|---|
| GET | `/api/mail?folder=inbox\|sent\|archive&q=&unread=&cursor=` | `{messages: MailSummary[], cursor}` newest first, 50 per page. `q` searches (as one phrase; quotes and backslashes are dropped), `unread=true` only unread |
| GET | `/api/mail/unread` | `{count}` unread in the inbox |
| GET | `/api/mail/{id}` | `Mail`: summary plus `cc`, `html`, `files`. **Marks the mail read.** `read` is the state before opening |
| GET | `/api/mail/{id}/thread` | `{subject, messages: Mail[]}`: the whole conversation of the mail in every folder (Inbox, Sent, Archive, ...), oldest first, at most 30. Drafts and deleted mails are left out, the mail itself is always in. **Marks its unread mails read**; each `read` is the state before |
| GET | `/api/mail/{id}/attachments/{aid}?download=` | the attachment (images, PDF, plain text inline, rest as download) |
| GET | `/api/mail/{id}/attachments/{aid}/parts/{n}` | a file from inside an S/MIME signed mail, same rules |
| POST | `/api/mail/compose` | `{mode: new\|reply\|replyAll\|forward, id?, to[], cc[], subject, html, files[]}` -> 204, saved to Sent. `id` = the mail answered or forwarded (not for `new`). `files[]`: `{name, type, data}` (`data` base64), together at most 25 MB. Replaced `/api/mail/send` and `/api/mail/{id}/reply` |
| GET | `/api/mail/people?q=` | address suggestions `{name, address}[]` (school directory and people you mailed), from 2 characters |

- `html` is Microsoft's HTML and untrusted: the website renders it only through `mailHtml` ([MAIL.md](MAIL.md)). Inline images (`cid:`) are already rewritten to the attachment routes.
- `files[]`: `{id, name, size, type, url}`; open `url`, do not build the path yourself (files of signed mails live under `/parts/{n}`).
- `compose`: `html` is the own text as HTML (the website's editor). Replies and forwards go through an Outlook draft (`createReply`, `createReplyAll`, `createForward`): Outlook adds the quoted mail below the own text and, for a forward, the original attachments. Recipients always come from the request, also for replies (`subject` empty = Outlook's `RE:`/`WG:` subject). If anything fails after the draft was made, the draft is deleted. `html` may be empty for a forward or a mail with attachments.
- The MCP tools `send_mail` and `reply_mail` still take plain text (`mail.send`, `mail.reply`).

## Absences (WebUntis)

Own login for WebUntis (`/data/untis.json`), checked once at WebUntis before it is stored. A rejected login blocks all
syncing until the login is changed: schools lock accounts, so nothing retries. Times are minutes since midnight.
Background and rules: [ABSENCES.md](ABSENCES.md).

`sync` = `{configured, lastSync, lastError, blocked, stale}`. An absence entry = `{id, date, start, end, excused, status,
untisReason, late, lateMinutes, units}`. Errors of this area: `400 bad_request`, `400 letter` (a day without a reason, detail
names the days), `400 untis_login` (detail says why: rejected, school not found, not reachable), `403 forbidden` (PDF link).

| Route | What |
|---|---|
| `GET /api/absences` | `{sync, name, klasse, days}`; a day has `date, status (excused, partial, open), reason, exportedAt, absences[]` |
| `POST /api/absences/sync?force=` | pulls WebUntis when the data is older than 30 min (force: now, at most once a minute); returns `sync` |
| `PUT /api/absences/{date}/reason` | `{reason}`: the own reason of a day (goes into the letter) |
| `POST /api/absences/letter` | `{dates}` -> the Entschuldigung PDF; every day needs a reason; marks the days exported |
| `GET /api/absences/attendance?range=s1,s2,year` or `from=&to=` | `{range, total, subjects, groups, allSubjects}`, per subject `held, present, excused, unexcused, percent` |
| `POST /api/absences/groups`, `DELETE /api/absences/groups/{name}` | subjects counted as one (`{name, subjects}`) |
| `GET/POST /api/absences/login` | WebUntis login `{server, school, user, password, place}`; the password is never returned, empty keeps it; `server` may be a pasted login URL; `school` is the login name, the real name or empty is looked up; POST does one login at WebUntis when the login changed |
| `GET /api/mcp/pdf?dates=&exp=&sig=` | signed 15 min link from the MCP tool `excuse_pdf`, no login |

## Moodle

The school Moodle (moodle.spengergasse.at) through its mobile app web service. Own login (`/data/moodle.json`), checked
once at Moodle before it is stored; a rejected login blocks every call until the login is changed. Every read is cached
for 60 s on the server; `POST /api/moodle/refresh` empties that cache (the reload button). Times are ISO UTC.
Errors: 409 `moodle_not_connected` (no login, or Moodle rejects it), 400 / 404 / 502 `moodle` with Moodle's message.

| Route | What |
|---|---|
| `GET /api/moodle` | `{due, courses}`: open to-dos of the timeline, due within 180 days or overdue for 30 (`cmid, name, course, courseId, type, due, overdue, url`) and the courses (`id, name, short, grade, progress, lastAccess`), last used first |
| `POST /api/moodle/refresh` | empties the cache, 204 |
| `GET /api/moodle/courses/{id}` | `{id, name, total, grades, sections}`; a section has `modules[]` with `cmid, name, type, url, description (HTML), files[], link, done, restricted, dates[]`, assignments also `status` (none, draft, submitted, reopened) and `grade`. `total` = course total when graded, `grades` = graded items that are not an assignment row |
| `GET /api/moodle/courses/{id}/grades` | every grade item, graded or not (the website uses `grades` of the course instead): `name, type, total, cmid, grade, range, percentage, weight, feedback, gradedAt` |
| `GET /api/moodle/assignments/{cmid}?course=` | the assignment: `description (HTML), attachments, due, cutoff, files, maxFiles, maxBytes, onlineText, submitButton, submission {status, canEdit, needsSubmit, files, text}, feedback` |
| `GET /api/moodle/choices/{cmid}?course=` | a choice activity: `{name, intro (HTML), multiple, answered, canAnswer, note, options[], unanswered[]}`, an option has `id, text, checked, disabled, count, max, people[]` |
| `GET /api/moodle/publications/{cmid}` | a publication (student files): `{own[] {id, name, state}, files[] {id, name, modified, by}, canUpload}`. The plugin has no app API: read from the Moodle website with a session logged in with the stored password |
| `GET /api/moodle/publications/{cmid}/files/{id}?download=` | one of its files, inline like `/file` |
| `POST /api/moodle/publications/{cmid}` | `{add: [upload ids], remove: [file names]}` changes the own files through Moodle's own Edit/upload form (limits checked first; a new file with a taken name replaces it; visible to everyone) -> the publication afterwards |
| `GET /api/moodle/publications/{cmid}/zip` | all published files as one zip (Moodle builds it) |
| `POST /api/moodle/choices/{cmid}?course=` | `{options: [ids]}` picks for real -> the choice afterwards |
| `POST /api/moodle/uploads?name=` | raw file body (max 100 MB) -> `{id, size}`; waits an hour at most for a submission |
| `POST /api/moodle/assignments/{cmid}/submission?course=` | `{add: [upload ids], remove: [file names], text}` -> the assignment afterwards. Files already there are kept |
| `POST /api/moodle/assignments/{cmid}/submit?course=` | submits a draft for grading (assignments with a submit button) -> the assignment afterwards |
| `GET /api/moodle/file?url=&download=` | a Moodle file (`view` of a file): PDF, images, text, media inline, the rest as download. Only addresses on the Moodle itself |
| `GET /api/moodle/page?url=` | `{html}` of a page activity (untrusted: sanitize) |
| `GET/POST /api/moodle/login` | `{configured, url, user, blocked}` / `{user, password, url?}`; the password is never returned, empty keeps it |
| `PUT /api/mcp/moodle-upload/{id}?exp=&sig=`, `GET /api/mcp/moodle-file?url=&exp=&sig=` | signed 15 min links from the MCP tools `moodle_upload_link` and `moodle_read_file`, no login |

## Books (digi4school)

The school books from digi4school.at (docs/BOOKS.md). Own login (`/data/digi4school.json`), checked once before it is
stored; a rejected login blocks every call until it is changed. A book is downloaded into `/data/books/<id>` the first time
it is opened. Page numbers `n` are viewer pages (1-based, all volumes in a row); `label` is the printed page.
Errors: 409 `books_not_connected`, 404 / 400 / 502 `books`.

| Route | What |
|---|---|
| `GET /api/books?refresh=` | `{configured, user, blocked, books[]}`: a book has `id, code, title, publisher, state (none, loading, text, partial, ready, error), pages, done, error, cover, text`. The shelf is cached 5 min; `refresh` reads it again |
| `POST /api/books/{id}/open` | starts the download unless the book is there -> the book: `{id, title, publisher, pages[] {label, w, h}, toc[] {title, page}, state, done, error, text}` (`pages` empty until the text is in) |
| `GET /api/books/{id}` | the same without starting anything; 404 when never opened |
| `DELETE /api/books/{id}` | drops the downloaded files and text |
| `GET /api/books/{id}/pages/{n}.svg` | one page, images inlined, cached for good; 404 while not downloaded |
| `GET /api/books/{id}/text/{n}` | the page's text runs `[[x, top, width, height, text]]` in the SVG's coordinates; `404` for a book not downloaded or a page it does not have (same for `pages/{n}.svg`) |
| `GET /api/books/{id}/cover.jpg` | first page thumbnail |
| `GET /api/books/search?q=&book=` | full text search (word prefixes, all words, accents ignored, ß = ss): `[{book, page, label, snippet, title}]`, `\x02...\x03` marks the words; with `book` that book in page order, else the best over all books (200 max) |
| `GET/POST /api/books/login` | `{configured, user, blocked}` / `{user (email), password}`; empty password keeps it |

## MCP

`POST /api/mcp`: MCP over streamable HTTP (stateless JSON-RPC), bearer token from `DATA_DIR/mcp-token`. Not behind the Pocket ID gate (personal-infra `apps/school-hub/mcp-route.yaml`), tailnet only.

Go server (`server-go`): the same endpoint through mcpkit. A caller without a token gets 401 with `WWW-Authenticate: Bearer resource_metadata=...`; `GET /.well-known/oauth-protected-resource/api/mcp` names the issuer (Pocket ID), whose access tokens must carry `aud` = `https://school.galsever.com/api/mcp` and the caller must be in group `personal`. The token in `DATA_DIR/mcp-token` still works (legacy, calbot). Answers are JSON (no SSE). Tool annotations: read tools `readOnlyHint`, the writes `destructiveHint` false or true (sends, submit, turn in, vote, removals).

| Area | Tools |
|---|---|
| Chats | `list_chats`, `read_messages`, `send_message` |
| Teams and files | `list_teams`, `list_files`, `read_file` (PDF/Office text) |
| Assignments | `list_assignments`, `get_assignment`, `add_assignment_file`, `remove_assignment_file`, `turn_in`, `undo_turn_in` |
| Mail | `list_mail`, `read_mail`, `send_mail`, `reply_mail` |
| Absences | `absence_days`, `new_open_days`, `set_reason`, `attendance`, `excuse_pdf`, `refresh` |
| WebUntis | `timetable`, `exams`, `homework` |
| Uploads | `upload_link` (`moodle_upload_link` is the same tool) |
| Books | `books_list`, `books_search`, `books_read` |
| Moodle | `moodle_deadlines`, `moodle_courses`, `moodle_course_contents`, `moodle_assignment`, `moodle_grades`, `moodle_read_file`, `moodle_upload_link`, `moodle_submit_assignment`, `moodle_choice`, `moodle_choose`, `moodle_publication`, `moodle_publication_change` |

Writing tools (readOnlyHint false, only on the owner's word): `send_message`, `send_mail`, `reply_mail`, the Teams assignment writes `add_assignment_file`, `remove_assignment_file`, `turn_in`, `undo_turn_in` (allowed since his decision 2026-11-10, before that no turn-in via MCP), `set_reason`, `new_open_days` (marks days asked), `upload_link`, `moodle_submit_assignment`, `moodle_choose`, `moodle_publication_change`.

A local file reaches the hub in two steps for every hand-in: `upload_link` gives an `upload_id` and a signed link, `curl -T <file> '<url>'`, then pass the id to `add_assignment_file` (Teams, My work, not turned in), `moodle_submit_assignment` or `moodle_publication_change`. `get_assignment` lists `resource_id` for each file of My work.

`timetable`, `exams`, `homework` are the former `untis-mcp` (Go, stdio) with the same shapes, on the hub's WebUntis login: one login + logout per fetch, answers cached 5 min, a rejected login sets the absences' `auth_blocked` and is never retried.

Moodle tools are the former `moodle-mcp` (Go, stdio) with the same shapes. `moodle_submit_assignment` changes the real
submission. A local file gets to the hub in two steps, because the server cannot read the model's disk:
`moodle_upload_link` returns an `upload_id` and a signed link, `curl -T <file> '<url>'` sends the file, then
`moodle_submit_assignment` takes the `upload_id`. `moodle_read_file` answers text (PDF, Word, PowerPoint, OpenDocument,
HTML, code), images as images, and a signed `download_url` for everything else.

`list_teams` and `list_chats` use the own display names; hidden teams and channels are still listed, marked `(hidden)`.
