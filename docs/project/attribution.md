# Attribution & license

## License

CargoShip is released under the [Apache 2.0 License](https://github.com/scttfrdmn/cargoship/blob/main/LICENSE).

## Built on SuitcaseCTL

CargoShip is built on the foundation of **SuitcaseCTL**, developed by Duke
University's DevOps team and released under the MIT License. We're grateful for
their work in research data archiving, which made this project possible.

- **Original project:** SuitcaseCTL
- **Author:** Duke University DevOps Team
- **License:** MIT
- **Repository:** [gitlab.oit.duke.edu/devil-ops/suitcasectl](https://gitlab.oit.duke.edu/devil-ops/suitcasectl)

## Concepts inherited from SuitcaseCTL

Early CargoShip carried over several architectural patterns from SuitcaseCTL.
Some evolved into today's design; others were later removed:

- **Suitcase metaphor** — breaking large datasets into manageable compressed chunks,
  now tuned for S3 object sizing. It lives on as the chunker.
- **Pluggable transport** — a modular transport layer, evolved into native AWS SDK
  integration.
- **Hierarchical configuration** — Viper-based config files. The environment-variable
  overrides were removed; no config key is read from the environment.
- **Porter pattern**, **inventory system** and **travel-agent pattern** — central
  orchestration, file discovery and a status channel. They were removed in the
  legacy cleanup (#120) and replaced by the streaming pipeline; see the
  [roadmap](/project/roadmap).

## Acknowledgments

CargoShip stands on the work of the Duke University DevOps team, the Go community,
AWS and its SDKs, and the many open-source libraries the project depends on. We aim
to keep contributing back in the same open-source spirit.

## See also

- [Architecture](/project/architecture).
- [API stability & versioning](/project/versioning).
