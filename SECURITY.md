# Security Release Process

Rook is a large growing community of storage providers, contributors, and users. The Rook community
has adopted this security disclosure and response policy to ensure we responsibly handle critical
issues.

## Security Audit

A third party security audit was performed in December 2019 by
[Trail of Bits](https://www.trailofbits.com/). The full security report has been published and is
[available for download](https://drive.google.com/file/d/1rOwrwYmBUpLUm6W5J5rhXvdVit818hWJ/view?usp=sharing).

Rook performs regular security audits using the latest available LLM models for each release.
Security fixes created as a result are reported following the processes outlined below.

## Product Security Team (PST)

Security vulnerabilities should be handled quickly and sometimes privately. The primary goal of this
process is to reduce the total time users are vulnerable to publicly known exploits.

The Product Security Team (PST) is responsible for organizing the entire response including internal
communication and external disclosure.

The initial Product Security Team will consist of the set of maintainers that volunteered. The PST
must consist of at least two Rook maintainers. PST members must subscribe to all security-related
mailing lists, Slack channels, GitHub groups, etc.

### Mailing lists

* [cncf-rook-security@lists.cncf.io](mailto:cncf-rook-security@lists.cncf.io):
  for any security concerns.
  Users should mail reports to this address, and PST members will use it for official responses.

## Disclosures

### Private Disclosure Processes

If you find a security vulnerability or any security related issues, please **DO NOT** file a public
issue. **Do not** create a GitHub issue. Instead, send your report privately to
[cncf-rook-security@lists.cncf.io](mailto:cncf-rook-security@lists.cncf.io).
Security reports are greatly appreciated, and we will publicly thank you for it as you prefer.

Before sending a report, see [Access Control and Security Boundaries for Rook Resources](design/ceph/access-control.md) for
which inputs Rook treats as administrative, such as creating, editing or deleting Rook custom
resources. If a principal that holds none of those grants can obtain one, can reach data or
privileges beyond what it was given, or you are unsure, send the report.

Please provide as much information as possible so we can react quickly. For instance, that could
include:

* Description of the location and potential impact of the vulnerability
* A detailed description of the steps required to reproduce the vulnerability
  (POC scripts, screenshots, and logs are all helpful to us)
* Whatever else you think we might need to identify the source of this vulnerability
* Suggested fixes for the vulnerability are welcome but not required

### Public Disclosure Processes

If you know of a publicly disclosed security vulnerability please **IMMEDIATELY** email
[cncf-rook-security@lists.cncf.io](mailto:cncf-rook-security@lists.cncf.io) to inform the Product
Security Team (PST) about the vulnerability so we start the patch, release, and communication process.

If possible the PST will ask the person making the public report if the issue can be handled via a
private disclosure process (e.g., if the full exploit details have not yet been published). If
the reporter denies the request for private disclosure, the PST will move swiftly with the fix and
release process. In extreme cases you can ask GitHub to delete the issue, but this generally isn't
necessary and is unlikely to make a public disclosure less damaging.

## Rook Team Resolution

All of the timelines below are suggestions and assume a Private Disclosure. If the Team is dealing
with a Public Disclosure all timelines become ASAP. If the fix relies on another upstream project's
disclosure timeline, that will adjust the process as well. We will work with the upstream project to
fit their timeline and best protect our users.

Process steps are as follows:

1. A Fix Lead volunteers or is selected by round-robin
2. The Fix Lead identifies relevant engineers (the Fix Team) to provide input and complete work
3. The Fix Team triages the report to assess validity and plan a resolution
    1. The Fix Team agrees on a [CVSS](#cvss-calculation) score for the issue
    2. The Fix Team agrees on whether to develop the fix privately or publicly based on user risk
4. The Fix Lead responds to the disclosure via the mailing list (private) and/or other channels as
    appropriate for the report
    1. If the issue is valid, CVSS and approximate timelines should be part of the response
    2. If the issue is determined to be invalid, reasons must be given to justify
    3. This should be done within the first 24 business hours of disclosure
5. Assuming validity, the Fix Lead creates a GitHub Security Advisory (GHSA) to track resolution
    1. The GHSA is not immediately made public
    2. A CVE ID will be requested for the advisory, but it may take weeks to months to be assigned
    3. The Fix Team will not wait for a CVE ID to be assigned before continuing with the fix
6. The Fix Team must make good-faith attempts to resolve the issue within 7 working days
    1. The team should communicate with reporters if this timeline cannot be met
7. Once the fix is merged, it will be released with Rook's next release
    1. The release will be expedited when appropriate
    2. When not expedited, a release within 15 working days of disclosure is expected
8.  Upon release, the GHSA will be made public, and release notes will mention the resolved GHSA

### CVSS Calculation

Rook uses [CVSS v3.1](https://www.first.org/cvss/v3.1/specification-document) for CVE scoring.
The Fix Lead has final call on the calculated CVSS. Rook takes the stance that it is best to make
a quick resolution rather than have a perfect CVSS score.

The CVSS score is used to determine whether a GHSA is created for a reported issue. Scores of 7.0
(high) and above will always get a GHSA. The Fix Team may decide to create a GHSA for medium
severity issues (scored 4.0-6.9) if they deem it appropriate.

Low severity issues (scored 0.1-3.9) will not receive a GHSA and are not eligible for this
documented process unless the PST believes the issue merits a special exception.

### Embargo Policy

With the advent of LLMs with powerful vulnerability detection, Rook takes the stance that quick
resolution of issues is much more impactful to users than security embargoes. As such, the embargo
on communication is only assumed to exist between the initial private report and an official Rook
release whose release notes mention a GHSA. Issues without a GHSA are assumed not embargoed.

The PST may opt to use a longer embargoed process when deemed necessary, which must be communicated
to and discussed with the issue submitters.

In the unfortunate event you share the information beyond what is allowed by this policy, **please**
urgently inform the [cncf-rook-security@lists.cncf.io](mailto:cncf-rook-security@lists.cncf.io)
mailing list of exactly what information leaked and to whom.

### Joining the Rook Security Team

New membership requests are sent to [cncf-rook-security@lists.cncf.io](mailto:cncf-rook-security@lists.cncf.io).
In the body of your request, please include your name, company affiliation, and any other
information to help justify your request to be added. The PST will follow up on the request.
