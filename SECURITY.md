# Security policy

Shadow Lane sits on the request path of an LLM service and stores copies of prompts and answers, so security reports matter.

## Reporting a vulnerability

Report it privately through GitHub: on the repository's **Security** tab, choose **Report a vulnerability**. Do not open a public issue for it.

Include the version or commit, what an attacker can do, and the steps to reproduce. You will get an acknowledgement within a week. Please wait for a fix to ship before disclosing.

## Supported versions

Shadow Lane is pre-1.0 and has no release yet. Fixes land on `main` only.

## Scope

In scope:

- The proxy changing, delaying or failing a user's request or answer because of capture, the candidate or the judge.
- Stored payloads: masking that a documented pattern should have caught, a credential that was stored and not dropped, payloads kept past their retention, an opt-out that was not honoured.
- The worker executing or forwarding a tool call a model proposed, or reaching anything but the database and its declared inference endpoints.
- Text from a model steering the judge prompt in a way the delimiters should have stopped.
- A run spending past its limit, or a call being sent twice.
- The Helm chart's NetworkPolicies, security contexts and secret handling.

Out of scope: masking of names and free text, which pattern masking does not attempt and the README says so, and anything that needs write access to the database or the run specs.

## What is not there yet

Images are not signed and have no SBOM. Build from source until a release says otherwise.
