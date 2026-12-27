# Vendored vibeD API definition

hiveD's vibeD Executor talks to vibeD through a client generated from a copy of
vibeD's OpenAPI definition. hiveD does not import the vibeD module (ADR-0003,
ADR-0004).

- Source: https://github.com/vibed-project/vibeD, branch `main`
  (commit `0ff00c6b3e6028287068ea0ff3daef48f3aacf2b`). No vibeD release has jobs yet: replace this with the
  first release that does.
- License: Apache-2.0, see `LICENSE`
- The whole `api/openapi.yaml`. The client is generated from its `jobs` and
  `ops` operations only (`internal/executor/vibed/vibedapi/oapi-codegen.yaml`).

The file is unmodified. A test compares it with the checksum below. To update,
copy `api/openapi.yaml` from a newer vibeD release, change the commit and the
checksum here, and run `make vibed-client`.

## Checksum (SHA-256)

    a8beef0faf72243223ea76a9eb067cbdfe01831cdd14982cf5528af51d94db23  api/openapi.yaml
