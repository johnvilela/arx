# arx

A light and safe way to deploy apps on your own Linux server.

Arx is at its start: today it serves a hello world page.

## Development

It needs Go 1.27.5 or newer.

```sh
make setup      # turn on the commit hook
make dev        # http://127.0.0.1:8080
make -j check   # all tests and checks
make prod       # build bin/arx
```

## Settings

| Variable   | Default          | Use                      |
| ---------- | ---------------- | ------------------------ |
| `ARX_ADDR` | `127.0.0.1:8080` | Address of the web page  |
| `ARX_DB`   | `arx.db`         | Path of the database file |
