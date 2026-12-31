# Arx

Arx is a light alternative to Dokploy, written in Go with SQLite. It runs on one Linux VPS and deploys and manages apps from a simple and beautiful web page. Light means fewer features, never less safety: arx must be at least as safe as Dokploy.

## Project rules

- Use TDD for everything: write a failing test, see it fail for the expected reason, write the minimum code to pass, then refactor with green tests.
- Keep 100% statement coverage: `make cover` must pass. Reach it with real failures (a closed database, a missing folder), not with mocks.
- Avoid external dependencies: each one adds attack surface. Use the Go standard library, then a module that is already in `go.sum`. Add a new one only when the alternative is less safe, such as our own cryptography, and explain it to the user.
- Write the smallest code that fully solves the task.
- Keep project rules in this file; do not duplicate them as ai-memory pages.

## Performance

- Keep arx light: `make install-test` fails when it uses more than 20 MB of memory at rest or when the binary has more than 15 MB.
- The limits are for arx only. Traefik runs as the service `arx-proxy` and uses about 120 MB: turn on only the features that arx needs.
- Do no work at rest: no polling when an event or a request can start the work.
- Measure before and after an optimization. Do not keep one that has no measured effect.

## Security

- Safety comes first. When the fastest or the simplest way is not the safest way, choose the safest way.
- Deny by default. Every new route needs authentication, unless it is public on purpose and a test says so.
- Listen on localhost by default. Never send credentials over plain HTTP on a public address.
- Never put a secret in a log, an error response, a URL or the repository. Never store a password or a token as plain text.
- Access to Docker is root access to the server. Never pass input from a request to Docker without authentication and validation, and never expose the socket.
- The proxy faces the internet: never give it access to Docker or to the data of arx. arx talks to it only with files in `ARX_ROUTES`.
- `install.sh` has the version and the checksums of Traefik. Change them together, and never skip the check.
- Pass arguments to commands as a list. Never build a shell command from input.
- Use placeholders in SQL. Never build a query from input.
- Keep the Content-Security-Policy strict: no inline scripts or styles, and no files from other sites.
- Test the attack too, not only the correct use.

## Pages

- Use only HTML, CSS and JavaScript: no framework, no build step and no files from other sites. Every page must work without JavaScript.
- The look is an old terminal, full width. Orange is the only color: green, yellow and red only show the state of something, always with a text.
- Take the values from the variables in `style.css`. A new public file goes in `assets` in `web.go`, so browsers can cache it.

## Validation

- `make -j check-fast` runs the vet, format, coverage and vulnerability checks and `make browser-test`. It takes some seconds: run it for each commit.
- `make -j check` adds the race detector (`make race`) and `make install-test`. It takes some minutes: run it one time, before a push.
- `make install-test` runs `install.sh` on real distributions in containers. It needs Docker. Pebble takes the place of Let's Encrypt: never use the real one in a test. Keep `install.sh` in POSIX sh, and check every download.
- `make app-test` gives a public domain to an app on a server in a container that stays between the runs. It takes about 20 seconds: run it after a change in the deployment, the proxy or the routes. `make install-test` runs it too. `docker kill arx-app-test` removes the server.
- `make browser-test` runs the JavaScript of the pages in headless Chromium or Chrome.
- `make vps` enters a light test server, `make vps-stop` stops it and `make vps-reset` deletes it. After a change in `test/vps`, run `make vps-test`: `make check` does not run it. Try the installer there, and never on the PC of the user.
- `make dev` runs arx with a development database. `make prod` builds `bin/arx`.

## Commits

- Commit each small feature on its own as soon as it is done and `make -j check-fast` passes. Do not mix features in one commit. Push when the whole task is done and `make -j check` passes. Never create a tag: a tag publishes a release.
- Write commit messages in the commitlint (Conventional Commits) pattern: `type(scope?): subject`, e.g. `feat: add login page`.
- Never add a `Co-Authored-By` trailer, or any other attribution, for an AI agent.
- `make setup` turns on the hook that checks these two rules. Never skip it with `--no-verify`.
