# Stored schemas

Tests validate manifests against these copies, so they do not need the internet.
Each `.gz` file holds one schema, byte for byte as its upstream project published it.

`sources.txt` has one line per schema:

1. the file here
2. the address from which KSail requests the schema
3. the upstream commit that holds this version
4. the Git object ID of the uncompressed file in that commit

A test compares each copy with its object ID.

The copies are snapshots, often older than what KSail downloads today. The tests
therefore do not notice an upstream change. To update a copy, replace the file and its
line.

To add a schema, compress the upstream file with `gzip -9n` and add its line. Check that
the object ID is the one upstream has at that commit: the test only compares the copy with
the line. If a test uses a type that the CRDs-catalog has no schema for, add its address to
`absent` in `schemacache.go` instead.

The Kubernetes schemas come from
[kubernetes-json-schema](https://github.com/yannh/kubernetes-json-schema) under its
[notice](KUBERNETES-LICENSE) and the [Apache License 2.0](APACHE-2.0). The Flux
and Kyverno schemas come from the
[CRDs-catalog](https://github.com/datreeio/CRDs-catalog) under its
[MIT license](CRDS-CATALOG-LICENSE).
