# BloodDesk setup

Use the [BloodDesk 4.1.0 sources](https://github.com/Dafenxz0/blooddesk/tree/v4.1.0) and Blood 0.0.28. The stock CLI listens on all interfaces. The Control build accepts `--control-loopback`, binds the host's TCP and UDP sockets to IPv4 loopback and uses WebSocket video. BloodDesk v4 already omits pairing data from the public page.

**Upgrading from v3:** stop sharing, rebuild the CLI in a fresh directory and update the worker node and CLI together. The v4 handshake is incompatible with v3. You can keep the same `screen.cli` path and port. Control serves the matching viewer automatically.

Run these commands from the Control checkout with Python 3 and the [Blood compiler](https://github.com/anomalyco/blood/tree/v0.0.28) on your path. Use a native toolchain for the worker. For Windows, install LLVM and the Windows SDK. For Linux Wayland, install the PipeWire, SPA and systemd development headers **before building**. Missing headers cause the upstream build to omit portal capture.

```sh
git clone --branch v4.1.0 --depth 1 https://github.com/Dafenxz0/blooddesk.git ../blooddesk-4.1.0
python3 examples/blooddesk/prepare.py ../blooddesk-4.1.0 ../blooddesk-control-4.1.0
cd ../blooddesk-control-4.1.0
blood build --release --opt z -o blooddesk-control
```

Use `blooddesk-control.exe` for the Windows output. Set `BLOOD_CPU=x86-64` for older x86-64 processors. Keep the upstream MIT license with any binary you distribute. `prepare.py` writes a new source tree and leaves the checkout intact. Use this build only for Control hosting.

Install the binary for the desktop user. Merge [node-config.json](node-config.json) into the worker's profile, substitute its absolute executable path and restart the idle node. On Wayland, the desktop portal must support screen capture. Approve the monitor and remote interaction when prompted. The prepared build requests permission for one session. It fails startup if Wayland capture is unavailable.

See [live screen](../../docs/screen.md) for hosting, viewing and stopping.
