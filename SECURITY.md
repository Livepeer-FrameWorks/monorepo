# Security Policy

We welcome security reports. This document says what you may test, how to report what you
find, and the safe harbor for research that follows it.

## Testing

**Testing the security of the hosted FrameWorks service needs our written permission first.**
This covers all testing, by hand or with tools, of everything we run in production: the
websites, the APIs, the ingest and playback servers, and the hosts behind them.

- **You do not need permission to test a copy you host yourself.** FrameWorks is open source.
  See the [self-hosting guide](https://logbook.frameworks.network/operators/deployment/). Use your own
  machines, accounts, and data.
- **To ask for permission**, email security@frameworks.network. Tell us what you want to test,
  when, from which addresses, and with which account. Wait for our written reply, and stay
  within what it allows.
- If you come across a problem during normal use, stop there and report it. You do not need
  permission to report.

## Reporting Vulnerabilities

**Do not open public issues for security vulnerabilities.**

**Preferred:** Report via [GitHub Private Vulnerability Reporting](https://github.com/livepeer-frameworks/monorepo/security/advisories/new).
This creates a private advisory where we can collaborate on a fix before public disclosure.

**Alternative:** Email **security@frameworks.network** with a description, steps to
reproduce, and potential impact.

We acknowledge reports within 48 hours. Once resolved, we credit reporters in release
notes unless they prefer anonymity.

## Safe Harbor

We consider security research and vulnerability disclosure conducted under this policy
to be authorized, lawful, and in good faith. If you act in accordance with this policy:

- We will **not pursue or support legal action** against you for accidental, good-faith
  violations, including under anti-hacking laws (e.g. the CFAA) or anti-circumvention
  laws (e.g. the DMCA).
- We consider your research **authorized access** for the purpose of any applicable
  computer-misuse statutes, so that it does not constitute unauthorized access.
- If a third party brings legal action against you for activity that complied with this
  policy, we will make our authorization known.

You are expected to comply with all applicable laws. If in doubt about whether a
specific action is authorized, ask us first at security@frameworks.network. This safe
harbor applies only to legal claims under our control; it cannot bind third parties.

## Limits

These apply to any test of the hosted service, including one we gave permission for, unless
our written reply says otherwise:

- Do not access, change, or copy data of **any tenant other than a test account you
  control**.
- No **denial of service**, load testing, or high-volume scanning.
- Do not **disrupt live streams** or push media to ingest endpoints you do not own.
- No spam, social engineering of staff or customers, or physical attacks.
- Do no more than is needed to show the issue. If you find credentials, personal data, or
  keys, stop, do not save or share them, and tell us in the report.

## Accounts That Probe

We may suspend accounts and block networks that test the hosted service without permission.
If you think we made a mistake, email security@frameworks.network.

## Disclosure

- Report each issue as soon as you can after discovery.
- Give us a reasonable time to remediate before any public disclosure, and coordinate
  timing with us (**coordinated disclosure** — ask before publishing).

## Supported Versions

Only the latest release receives security updates.

## Security Practices

- Dependencies monitored via Dependabot (Go, NPM, GitHub Actions)
- Docker images built with SBOM and provenance attestation
- All PRs require code review (CODEOWNERS)
- Secrets managed via environment variables (Vault in production)
- No credentials committed to the repository
