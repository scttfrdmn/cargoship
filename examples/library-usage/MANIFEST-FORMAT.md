# Manifest format: moved

This file used to hold a second manifest specification ("Version 1.0"), which
disagreed with the real format. It has been removed. The one specification is the
[Archive & Manifest Format Spec](https://cargoship.app/reference/format/), whose
overview page holds the versioning rules and the reader contract:

- [Manifest schema](https://cargoship.app/reference/format/manifest): every
  struct and field, with its JSON tag.
- [Archive layout & shard keys](https://cargoship.app/reference/format/archive-layout):
  object keys and the tar entries in a chunk.
- [Reading archives (Go library)](https://cargoship.app/reference/format/library-api):
  the `pkg/manifest` API.

Its source is in [`docs/reference/format/`](../../docs/reference/format/).
