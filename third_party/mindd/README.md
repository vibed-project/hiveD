# Vendored mindD API definitions

hiveD talks to mindD through its own client, generated from copies of mindD's
protobuf files. hiveD does not import the mindD module (ADR-0004).

- Source: https://github.com/vibed-project/mindD, tag `v0.3.0`
  (commit `80eb44a12c77fcec022c3e1e01c5143200fd59d5`)
- License: Apache-2.0, see `LICENSE` and `NOTICE`
- Only the `kv` and `episodic` blocks, which are what hiveD uses, and
  `common`, which `episodic` imports for its `derived_from` references.

The `.proto` files are unmodified. `buf.gen.yaml` moves the generated Go
package under hiveD's module. A test compares the files with the checksums
below. To update, copy the files from a newer mindD release, change the tag,
commit and checksums here, run `make proto`, and update the image version the
tests and the compose file use.

## Checksums (SHA-256)

    9dadfab5570e41d8c442bc5f59415b73c916ceb4c30fac7b241d12e1093b6362  proto/mindd/common/v1/common.proto
    64d1f2c651642578fbbf6a1e6f43807d8073ba6a546c52506b53978d4c7e5dac  proto/mindd/episodic/v1/episodic.proto
    23ef7e985c2aac65061fc5b6116812f4456ef8da733e5c2b04f912d24f806539  proto/mindd/kv/v1/kv.proto
