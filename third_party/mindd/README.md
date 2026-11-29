# Vendored mindD API definitions

hiveD talks to mindD through its own client, generated from copies of mindD's
protobuf files. hiveD does not import the mindD module (ADR-0004).

- Source: https://github.com/vibed-project/mindD, tag `v0.1.0`
  (commit `8c2c810151f5c4ccf3f28003b5a8c560ec2834df`)
- License: Apache-2.0, see `LICENSE` and `NOTICE`
- Only the `kv` and `episodic` blocks, which are what hiveD uses.

The `.proto` files are unmodified. `buf.gen.yaml` moves the generated Go
package under hiveD's module. A test compares the files with the checksums
below. To update, copy the files from a newer mindD release, change the tag,
commit and checksums here, run `make proto`, and update the image version the
tests and the compose file use.

## Checksums (SHA-256)

    125b0e80e5de3eb7402bab6f3283fd584922cdb15ac78c990e0c50d07727bba4  proto/mindd/episodic/v1/episodic.proto
    23ef7e985c2aac65061fc5b6116812f4456ef8da733e5c2b04f912d24f806539  proto/mindd/kv/v1/kv.proto
