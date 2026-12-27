# Vendored vibeD API definition

hiveD's vibeD Executor talks to vibeD through a client generated from a copy of
vibeD's OpenAPI definition. hiveD does not import the vibeD module (ADR-0003,
ADR-0004).

- Source: https://github.com/vibed-project/vibeD, tag `v0.9.0`
  (commit `5e42e65bfaa88754468975814fb0d2e3671d6ac6`), the first release with jobs.
- License: Apache-2.0, see `LICENSE`
- The whole `api/openapi.yaml`. The client is generated from its `jobs` and
  `ops` operations only (`internal/executor/vibed/vibedapi/oapi-codegen.yaml`).

The file is unmodified. A test compares it with the checksum below. To update,
copy `api/openapi.yaml` from a newer vibeD release, change the commit and the
checksum here, and run `make vibed-client`.

## Checksum (SHA-256)

    1bda05778adb9d1700d0ee6ef2bcee9849d417105ce8fdfef7bfb88cd87da9ab  api/openapi.yaml
