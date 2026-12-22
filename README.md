<p align="center">
 <img height="372" alt="Logo" src="https://github.com/user-attachments/assets/2bc6af8e-9568-468d-962e-7f336c034213" />
</p>
<h1 align="center">Monochroma</h1>

Monochroma is a [Navidrome](https://www.navidrome.org) fork that adds **Tidal streaming** as a seamlessly integrated virtual library. Your local music and Tidal's catalog appear side-by-side in the same UI and respond to the same Subsonic API. _Almost_ any Subsonic client just works.

---
## Index:

- [Self-hosting Guide](#self-hosting)
  - [Updating an existing instance](#updating-an-existing-instance)
- [Architecture](#architecture)
  - [Repository layout](#repository-layout)
- [How the Tidal Integration Works](IN%20DEPTH.md)
- [About AI usage in this project](#about-ai-in-this-project)
- [Contribution](#contribution)

---
# Self-Hosting

Monochroma is designed to run on a Linux VPS (Ubuntu/Debian) alongside one companion service, the playlist transferer (port 8080). Tidal is reached directly by the server itself: there is no separate audio service to run. You need a paid Tidal account (HiFi/HiFi Plus for lossless); free accounts can search but get a 403 on playback.

```bash
git clone https://github.com/monochroma-sp3/Monochroma.git
cd Monochroma
./setup.sh
```

`setup.sh` installs the required toolchains (Go, Node, npm/pnpm, Python), builds both web UIs (Navidrome's own admin UI at `/app` and the Feishin client at `/`) and then the server itself, sets up the playlist transferer in its own venv, writes `navidrome.toml`/`.env.local` from the example templates, walks you through linking your Tidal account (`./navidrome tidal login`), and, if you opt in, installs systemd services for the server and the transferer so the whole stack starts on boot. It's safe to re-run: existing pieces are detected and reused.

> **Building manually?** Don't use a bare `go build`: the server embeds `ui/build/*` at compile time and that directory isn't checked in, so a plain `go build` produces a binary whose `/app` returns *404 page not found*. Use `make build`, which builds the admin UI first, or run `setup.sh`.

Once running, open `http://localhost:4533` for the Feishin UI (`/app` for Navidrome's own admin UI). Put it behind a reverse proxy (nginx/Caddy) with TLS for anything beyond local use.

### Tidal account

```bash
./navidrome tidal login     # prints a link: open it, log in to Tidal, approve the device
./navidrome tidal status    # checks that the saved token works
```

The token is saved to `tidal_token.json` in the data folder (override with `[Tidal] TokenFile`). It grants access to your Tidal account, so keep it private; it is gitignored. Run `login` again to add more accounts; requests are spread across all of them. A running server picks up a new token without a restart.

## Updating an existing instance

Pull the new code and re-run the setup script. It doubles as the updater:

```bash
cd ~/Monochroma                                     # wherever you cloned it
cp navidrome.db navidrome.db.bak                    # cheap insurance
sudo systemctl stop monochroma transferer           # skip if you don't use the services
git pull
./setup.sh
sudo systemctl start monochroma transferer          # skip if setup.sh already restarted them
```

A few things worth knowing:

- **Stop the services before rebuilding.** The Go build writes over `./navidrome`, and Linux refuses to overwrite a running executable (`text file busy`), so the build fails if the server is still up.
- **Your configuration survives.** `setup.sh` rebuilds both web UIs, the server, and refreshes the Python dependencies, but it leaves `navidrome.toml`, `.env.local`, `tidal_token.json` and `transferer/.env` exactly as they are. It never re-prompts for anything already configured.
- **Upgrading from a version that used `hifi-api`?** Your Tidal login carries over: on first start (or `./navidrome tidal status`) the server copies `hifi-api/token.json` to `tidal_token.json`. If an old `hifi` service is still around, stop it first (`sudo systemctl stop hifi`); `setup.sh` then offers to disable and remove it. Once `./navidrome tidal status` says OK, the `hifi-api/` folder can be deleted.
- **Say yes to the systemd prompt again.** Re-installing the units is how you pick up changes to the service definitions themselves, and it restarts everything for you, so you can skip the final `start` command.
- **Database migrations are automatic.** They run on the next server start, which is why the backup above is worth the two seconds.
- **Local edits can block the pull.** If you've modified tracked files, `git pull` will complain; `git stash`, pull, then `git stash pop`. Note that `navidrome.toml` is gitignored, so ordinary configuration changes never conflict.

Always re-run the build after pulling, even for a change that looks like it only touched the frontend. Both UIs are compiled into (or served from disk beside) the binary, so new code does nothing until it is rebuilt.

---
# Architecture

One Go binary does almost everything: it serves both web UIs and the Subsonic API, and talks to Tidal directly. The only other process is the optional playlist importer.

```
 Browser: Feishin (/), admin UI (/app)       Subsonic apps
        │                 │                       │
        │ CSV / URL       │ /api, /auth, /rest    │ /rest
        ▼                 ▼                       ▼
 ┌──────────────┐  /rest  ┌─────────────────────────────────────┐
 │ transferer   ├────────►│ navidrome (Go, port 4533)           │
 │ Flask, :8080 │         │  server/      HTTP, native API,     │
 │ (optional)   │         │               Subsonic API          │
 └──────────────┘         │  core/tidal/  search, streaming,    │
                          │               discography, lyrics   │
                          └──────┬──────────┬────────────┬──────┘
                                 ▼          ▼            ▼
                            SQLite DB   local music   Tidal API + CDN
```

- **Virtual library.** Tidal artists, albums and tracks are stored in the same SQLite database as your local music, as metadata only. No audio is saved to the library.
- **Just-in-time sync.** Searching imports the matching results from Tidal, and opening an album loads its full track list. This works in both Feishin and Subsonic apps.
- **Background discography sync.** Artists you search for or open are queued, and all their albums, EPs and singles are imported slowly in the background. This grows the database; turn it off with `[Tidal] SyncDiscography = false`.
- **Lossless streaming.** The server fetches FLAC from Tidal (up to 24-bit/192 kHz) and proxies it as a native, seekable `.flac`, without re-encoding. If FLAC isn't available, it falls back to AAC.
- **Lyrics.** Local `.lrc`/`.txt` files and embedded lyrics come first, then Tidal's, time-synced when available. The order is set by `LyricsPriority`.
- **Accounts.** There is no public sign-up. The first visit creates the admin, who then creates the other accounts from **Platform → Accounts**.
- **Playlist import.** The transferer reads Spotify and Apple Music CSV exports or YouTube playlist URLs, matches each track through the server's Subsonic API, and creates the playlist in your account.

## Repository layout

| Path | What it is |
|------|------------|
| `core/tidal/` | Tidal integration: login, API client, sync, streaming, lyrics |
| `server/` | HTTP layer: `subsonic/` (Subsonic API), `nativeapi/` (REST API used by the web UIs) |
| `core/`, `model/`, `persistence/`, `scanner/`, `db/` | Navidrome's services, data model, SQLite storage, file scanner and migrations |
| `feishin/` | Feishin web client, the default UI. Served from `feishin/out/web` on disk |
| `ui/` | Navidrome's admin UI, embedded in the binary at build time |
| `transferer/` | Playlist importer (Python/Flask) |
| `setup.sh` | Installer and updater |
| `navidrome.toml.example`, `.env.example` | Configuration templates |

For the details of the Tidal integration, see [IN DEPTH.md](IN%20DEPTH.md).

---
# About AI in this project
I want to be very transparent on this topic:<br>
This project and platform was developed using **Claude Opus and Fable.**<br>
Although this is not your typical "vibecoded" skid project. I understand the structure of the server and the Tidal integration, while AI has covered more in depth, technical functions.<br>
As a matter of fact, `IN DEPTH.md` was written with the help of claude, so that the AI can better explain to more intelligent people than me how the little technical details fit together.<br><br>
**PRs made with AI can be accepted, as long as the user making the PR understands what they're doing and they correctly and fully test their changes.**
<br><br>



---
# Contribution

If you want to contribute to the project, you're welcome to **Star** the repository, **Contribute** to the codebase or, if you feel like it, **[Donate](https://ko-fi.com/monochromacc)**.<br>
IF you decide to publicly host your instance for others to use, you create an Issue starting with `[Instance]` and the link to your instance so it can be published in the repository.
