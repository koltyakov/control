<!-- Managed by control -->

# Live screen for the user

Use this when the user wants to watch or operate a worker's real desktop themselves. The worker opts in with an absolute `screen.cli` path, which registers `screen.run`. Installing a screen host and granting OS screen or input permissions need the user's approval. For your own GUI work use `control_desktop`; do not drive this view as a substitute.

`control screen view NAME`, or MCP `control_screen_view`, returns a loopback URL that admits any browser on this computer. Give it only to the user. Do not open it yourself unless asked. The view never starts a host. Always ask before starting one with `control screen host NAME` or MCP, because this shares the real desktop with full input.

Over MCP, call `screen.run` through `control_call` with `{"args":["status"]}`. BloodDesk PINs and TailRemote access codes stay on the worker. Do not look for them. Never replay uncertain effects.

- For `backend: blooddesk`, the default, use the [BloodDesk v4 loopback build](https://github.com/koltyakov/control/blob/main/examples/blooddesk/README.md). Use `["start"]` if `running` is false and `["stop"]` to stop. Clipboard, files and shell are disabled.
- For TailRemote, including older workers, run `["direct","on"]` then `["start"]` unless already sharing with Direct enabled. Direct listens on the worker's own network behind an access code. On Windows change Direct only while stopped to avoid an administrator prompt and timeout. Stop with `["stop"]` then `["direct","off"]` so sharing cannot resume at login.

Pause your own desktop changes on that worker while the user operates it. A lease does not keep the user's view out. Opening it can resize a virtual display, so take a fresh observation before you continue. Close the view with Ctrl+C or `control_forward_stop`. Sharing continues after the view closes. If you started the host, offer to stop it when the user finishes. See [setup, security and limits](https://github.com/koltyakov/control/blob/main/docs/screen.md).
