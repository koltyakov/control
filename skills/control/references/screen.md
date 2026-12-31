<!-- Managed by control -->

# Live screen for the user

Use this when the user wants to watch or operate a worker's real desktop themselves. It needs [TailRemote](https://github.com/LewisOrton/tailremote) on the worker and an absolute `screen.cli` path in the worker's profile, which registers `screen.run`. For your own GUI work use `control_desktop`; do not drive this view as a substitute. Installing TailRemote and granting OS screen or input permissions need the user's approval. Control does not install it.

`control screen view NAME`, or MCP `control_screen_view`, returns a loopback URL that admits any browser on this computer. Give it only to the user. Do not open it yourself unless asked. The view never starts TailRemote. If it reports that TailRemote is not running or its Direct listener is off, ask before `control screen host NAME`. That command shares the real desktop with full input, and TailRemote then also listens on the worker's own network behind an access code.

Over MCP, call `screen.run` through `control_call` with `{"args":["status"]}`. To host, run `["direct","on"]`, then `["start"]`, but neither if status already shows Direct enabled. While TailRemote runs on Windows, changing `direct` opens an administrator prompt on the worker and times out. Access codes are masked and stay on the worker; do not look for them. Never replay uncertain effects.

Pause your own desktop changes on that worker while the user operates it. A lease does not keep the user's view out. Opening it can resize a virtual display, so take a fresh observation before you continue. Close the view with Ctrl+C or `control_forward_stop`. Sharing continues until `["stop"]` and then `["direct","off"]`; after `stop` alone it returns when TailRemote next starts, for example at login. Offer both when the user has finished, unless it ran before. See [setup, security and limits](https://github.com/koltyakov/control/blob/main/docs/screen.md).
