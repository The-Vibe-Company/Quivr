# Quivr

[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Quivr is an open-source engine that turns incoming documents and images into search
and alerts. Send content through the HTTP API or connect a source and let Quivr
collect it. Plugins read file formats, prepare content for search and check new
documents against your alert rules.

Search runs when you ask. Alerts check new content as it becomes searchable.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs-site/images/diagrams/quivr-pipeline-dark.png">
  <img src="docs-site/images/diagrams/quivr-pipeline.png" alt="A flow from source connectors through normalizers and embedding to a shared index for search and alerts.">
</picture>

## Launch Quivr

For a local checkout, use Linux x86-64 or macOS on Apple Silicon. Install Git,
Make, Docker with Compose v2, the Go version in [go.mod](go.mod), Python 3.12
with `venv`, `curl` and `jq`. On macOS, enable x86-64 emulation for the
embedding container in Docker Desktop.

```bash
git clone https://github.com/The-Vibe-Company/quivr.git
cd quivr
make dev
eval "$(make -s env)"
```

[Run your first search](https://docs.quivr.thevibecompany.co/get-started/first-search)
to add an article and find a passage. Run `make down` to stop the stack and keep
its data. For published images and cloud deployment, see
[Launch Quivr](https://docs.quivr.thevibecompany.co/get-started/launch-quivr).

## Documentation

| Tab | Start here |
| --- | --- |
| [Overview](https://docs.quivr.thevibecompany.co/) | Tour the engine and see what happens to content as it arrives. |
| [Get started](https://docs.quivr.thevibecompany.co/get-started/launch-quivr) | Start Quivr and run a search. |
| [Guides](https://docs.quivr.thevibecompany.co/guides/add-content) | Add content, connect a source or watch a topic. |
| [Plugins](https://docs.quivr.thevibecompany.co/plugins/index) | Choose plugins for your installation. |
| [Operate](https://docs.quivr.thevibecompany.co/operate/install) | Install, secure and maintain Quivr. |
| [Build a plugin](https://docs.quivr.thevibecompany.co/build/overview) | Extend Quivr with your own plugin. |
| [Reference](https://docs.quivr.thevibecompany.co/reference/configuration) | Look up settings, commands and API fields. |

## Contributing

Start with the [contributor guide](docs/start/contributor.md) and
[repository instructions](AGENTS.md). See [SECURITY.md](SECURITY.md) to report
a vulnerability privately.

Quivr is developed by [The Vibe Company](https://www.thevibecompany.co) and
released under the [MIT License](LICENSE).
