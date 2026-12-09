# Security

## Report a problem

Use GitHub private vulnerability reporting: the Security tab of this repository → Report a vulnerability.
Or write to support@futmcp.com. Do not open a public issue for a security problem.

We answer within 7 days.

## In scope

- The `futmcp-browser` server: its four tools, and the rule that it touches only the Web App tab and the EA
  sign-in tab.
- The download of the Chromium zip and its sha256 check against the values in `revisions.go`.
- The unpack, rename and ad hoc signing of the app in `~/.futmcp/browser`.
- The local Chrome DevTools Protocol port of the futmcp browser.
- `tools/pin-chromium.sh`.

## Out of scope

- Bugs in Chromium itself: report them to the Chromium project.
- Actions of EA on your account.
- Problems that need a changed or a hostile copy of the server or of the browser on your own machine.
