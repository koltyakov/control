# BloodDesk v4 browser test

This fixture tests [live screen](../../../docs/screen.md) on a disposable Linux X11 desktop over direct Control WebRTC and the gateway relay. It uses its own gateway and worker. It never shares your desktop or uses your saved Control login.

Use Docker Compose with Linux arm64 or amd64 containers, Node.js and Google Chrome. Run from the repository root:

```sh
npm --prefix tests/console ci
sh tests/compose/blooddesk/test.sh
```

To operate the test desktop yourself, run `BLOODDESK_INTERACTIVE=1 sh tests/compose/blooddesk/test.sh`. Click inside the red terminal, type `test` and press Enter within 90 seconds. The terminal turns green and the window closes. Repeat in the second window for the relay.

1. Docker verifies the SHA-256 digests of the [BloodDesk 4.1.0 sources](https://github.com/Dafenxz0/blooddesk/tree/v4.1.0) and Blood 0.0.28 compiler. It builds the [loopback CLI](../../../examples/blooddesk/README.md) and Control from this checkout.
2. The worker runs under Xvfb. A standalone client runs `control screen host worker` and `control screen view worker`. Docker publishes the client end on a random loopback port. Chrome maps the view's address to that port so the original Host and Origin reach Control.
3. Playwright opens the view in a fresh Chrome profile. The test checks the v4 handshake, token-free acceptance and encrypted WebSocket frames in both directions. It reads the canvas before and after input. The terminal changes color only after receiving mouse down, mouse up and the expected text.
4. The test checks the worker's peer transport and removes the containers and volumes after each run.

This test covers video, keyboard and mouse input. It does not measure latency or cover audio, Wayland, Windows or macOS hosts.
