# toolpack

Generic [gigmcp](https://github.com/gigmcp/gigmcp) tool engine: a single
static MCP stdio server driven by a baked-in manifest + toolspec pair from
the [registry](https://github.com/gigmcp/registry). One binary serves any
registry service whose tools are declarative HTTP calls.

- `/app/manifest.yaml` — entitlements manifest (credential inject contract)
- `/app/toolspec.yaml` — tool→HTTP mappings (`manifests/<name>/<version>.toolspec.yaml`)

Built by the registry's `images/toolpack/Dockerfile` (FROM scratch, static
ELF). Sealed-tier credentials never reach this process: it sends the
`GIG_PLACEHOLDER` sentinel and the gateway's egress proxy injects the real
secret for allowlisted hosts only.

Override paths for local runs: `GIG_TOOLPACK_MANIFEST`, `GIG_TOOLPACK_SPEC`.
