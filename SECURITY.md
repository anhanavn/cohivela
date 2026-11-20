# Security policy

Cohivela stores decisions, their reasons and who approved them. A flaw that lets someone forge an approval, read another workspace's data or bypass authority is exactly the kind of problem we most want to hear about.

## Supported versions

Cohivela is pre-alpha and has no stable release yet. Security fixes are made on `develop` and included in the next release. Once 1.0 is released, this table will list the supported versions.

| Version | Supported |
|---|---|
| `develop` (pre-alpha) | Yes |

## Reporting a vulnerability

**Please do not open a public issue, discussion or pull request for a vulnerability.**

Report it privately through GitHub: open the repository's **Security** tab and choose **Report a vulnerability**. If that option is not available, open an issue that only asks for a private channel, without any detail of the vulnerability. Include in the private report:

- what an attacker can do, and under which assumptions (local user, agent, another workspace's member);
- steps to reproduce, ideally a failing test or a minimal script;
- the commit or version you tested.

## What to expect

| Step | Target time |
|---|---|
| Acknowledgement of your report | 3 working days |
| Initial assessment and severity | 10 working days |
| Fix or mitigation plan | Depends on severity; we keep you informed |

We coordinate the disclosure date with you, credit you in the advisory unless you prefer otherwise, and publish a GitHub security advisory once a fix is available.

## Scope and known limits

The trust model is documented in [architecture/07-cross-cutting.md](architecture/07-cross-cutting.md#71-trust-model). In particular, **local mode (the CLI with a database URL) trusts the operating-system user**: anyone who can run the CLI with the database credentials can act as any principal. Reports that only restate this documented limit are not vulnerabilities, but reports showing that a mode is weaker than documented are.

In scope, for example:

- an agent principal recording a human decision or validation without human credentials, beyond the documented local trust (for example through the HTTP API with an agent token);
- reading or linking data across workspaces;
- modifying or deleting rows that are documented as immutable;
- credentials or content appearing in logs or error messages.

Out of scope: denial of service through resource exhaustion on a local development setup, and vulnerabilities in dependencies without a demonstrated impact on Cohivela (please report those upstream).
