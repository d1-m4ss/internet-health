# Contributing

1. Install Go (the version in `go/go.mod`), Node and Docker. `cd go && make test` builds the embedded page and runs the Go tests; `npm install` installs the browser tests.
2. Write the failing test first (`go/internal/<package>/*_test.go`, or `tests/` for the page), then the change.
3. Run everything before opening a pull request:
   ```sh
   cd go && make test
   python3 -m unittest discover -s tests                   # release script, Unraid plugin, notification bridge
   CHROME_PATH=/path/to/chrome node tests/test_ui.cjs     # or: npx playwright install chromium
   CHROME_PATH=/path/to/chrome node tests/test_mobile_nav.cjs
   CHROME_PATH=/path/to/chrome node tests/test_speedtest_ui.cjs
   CHROME_PATH=/path/to/chrome sh tests/run_go_live.sh     # the real server on an invented history
   ```
4. The server is Go (`go/`); the page is the single file `src/index.html`, which `make sync-web` copies into the binary. Go modules are pinned by `go/go.sum`.
   The Python server of 1.x is gone from `main` (it is in the history up to the tag `v2.0.2`); `upstream/` keeps the original NetProbe_Python for attribution only.
5. Screenshots in `docs/screenshots` show invented data (English UI). Never add
   screenshots or fixtures taken from a real network: no real IP addresses, hostnames, router names or Speedtest servers.

## Unraid plugin

Prepared but not published: see [docs/UNRAID-PLUGIN.md](docs/UNRAID-PLUGIN.md). If you change the bridge, its cron file or the Docker template, add
a dated entry to `unraid-plugin/CHANGES.txt`.

## Releasing

Versions follow [semver](https://semver.org): `1.2.3`. The version lives in one place, `const Version` in `go/internal/version/version.go`
(shown by `GET /api/about` and in the page footer); between releases it reads `X.Y.Z-dev`. Everything that changes for users goes
under `## Unreleased` in the CHANGELOG as you work.

1. Wait for a green CI on `main`.
2. `python3 scripts/release.py release 1.2.3 --dry-run` shows the plan; without `--dry-run` it runs the Go tests, sets the version,
   turns *Unreleased* into `## 1.2.3 — <date>`, commits `Release 1.2.3`, tags `v1.2.3` and starts `1.2.4-dev` in a second commit.
3. `git push origin main v1.2.3` — the tag runs `.github/workflows/release.yml`: it checks that tag, code version and CHANGELOG agree, runs
   the tests, builds the image, checks the pinned base, starts the image on an empty folder, publishes
   `ghcr.io/<owner>/<repo>:1.2.3`, `:1.2` and `:latest`, and creates the GitHub Release with the CHANGELOG notes.
4. Check the package page once: the image should be public (it inherits the repository's visibility through the source label).

Guidelines: the UI stays one self-contained file with no external requests; user-visible text goes through the
`I18N` table (Russian **and** English); never invent data — missing measurements are gaps, not zeros; notification
text must stay free of control characters and backslashes (Unraid agents interpret `\n` escapes).
