# Contributing to LLM Shadow Lane

Thanks for helping. Shadow Lane is a proxy, a worker and a report generator that test a candidate LLM on real traffic without any user seeing its answers. Read [ARCHITECTURE.md](ARCHITECTURE.md) before a change that crosses components. It is the plan, and a note at its top lists where v0.1 differs.

## Questions and ideas

Open an issue for a bug you can reproduce, or for a feature with a concrete use case. Report security problems privately, as [SECURITY.md](SECURITY.md) describes.

## Making a change

1. Fork the repository and branch from `main`. Name the branch `feat/`, `fix/`, `docs/`, `chore/` or `refactor/` plus a short topic.
2. For a bug, write a test that fails first, then fix it.
3. Run the checks below. CI runs them too, and every one must pass before a merge.
4. Open a pull request against `main`. Its description should cover why the change is needed, what changed, and how you verified it.

Commit subjects follow `type(scope): subject`, for example `fix(proxy): a cut stream is counted once`.

## Checks

You need Go (the version in `go.mod`), Docker, Helm, and [golangci-lint](https://golangci-lint.run/) v2.16.

```bash
make check       # golangci-lint, helm lint, and every test under the race detector
make demo-local  # the whole pipeline as local processes, about a minute
make demo        # the same on a dedicated kind cluster, with the Helm chart
```

`make test` starts a throwaway PostgreSQL 17 in Docker on loopback, and `make test-db-down` removes it. The integration tests create and drop their own databases inside it. `make demo` creates the kind cluster `shadowlane-demo` and touches no other cluster, and `make demo-down` deletes only that one.

A change to the proxy's request path needs a test in `internal/proxy`, which must keep passing under `-race`. A change to the queue, leases or the budget ledger needs a test in `internal/e2e` against a real PostgreSQL.

## Docs and numbers

Behaviour changes update the README or [ARCHITECTURE.md](ARCHITECTURE.md) in the same pull request. A number you measured belongs in [docs/results](docs/results), with the command that produced it, the machine, and the number of runs. Numbers from fixture servers, from real models and from the latency benchmark stay in separate sections.

Never commit request or answer text from real traffic. `report.json` and `report.html` are content-free by design. `report-private.html` is not, and stays out of the repository.

## License

By contributing, you agree that your contributions are licensed under the [Apache License 2.0](LICENSE).
