# BloodDesk CLI and browser proof of concept

This fixture tests the upstream BloodDesk CLI on Linux X11 over a Control TCP tunnel. The [live screen integration](../../../docs/screen.md) uses a separate loopback build and handles login on the worker.

The automated test passed on Linux arm64 with Xvfb and FFmpeg, viewed in Chrome 159 on macOS. Chrome received H.264 over WebSocket and the desktop responded to a click and keystrokes over both Control transports. This run did not measure latency or test audio, clipboard, Windows or macOS hosts.

## Try it

Use Docker Compose with Linux containers, Node.js, and Google Chrome. Run from the repository root:

```sh
npm --prefix tests/console ci
sh tests/compose/blooddesk/test.sh
```

To operate the test desktop yourself, run `BLOODDESK_INTERACTIVE=1 sh tests/compose/blooddesk/test.sh`. Click inside the red terminal, type `test` and press Enter within 90 seconds. The terminal turns green and the window closes. Repeat in the second window for the relay.

The test builds Control from this checkout and downloads the [BloodDesk 3.5.1 CLI](https://github.com/Dafenxz0/blooddesk/releases/tag/v3.5.1) for Linux arm64 or amd64 into a disposable desktop image. Docker checks the release asset's SHA-256 digest. The test uses its own gateway and worker. It never shares the computer's desktop or uses a saved Control login.

1. BloodDesk runs in the foreground on a virtual X11 display in the worker's network namespace. Shell, files, clipboard and session takeover are disabled.
2. A standalone Control client runs `control tunnel worker 127.0.0.1:21118`. Docker publishes only the client end on a random loopback port.
3. Playwright opens the upstream page in a fresh local Chrome profile and enters a public test PIN. It makes `RTCPeerConnection` unavailable to this page so the viewer uses [its WebSocket fallback](https://github.com/Dafenxz0/blooddesk/blob/v3.5.1/src/web.blood#L1359-L1384). This tests the fallback explicitly. An ordinary tab will try WebRTC.
4. The test checks for video packets on `/ws` and reads the canvas before and after input. The terminal changes color only after receiving mouse down, mouse up and the expected text. The test checks the worker's actual peer transport, then tears down the containers and volumes. It runs once over direct Control WebRTC and once over the gateway relay.

## Upstream differences

| | [TailRemote 2.6.1](https://github.com/LewisOrton/tailremote/releases/tag/v2.6.1) | [BloodDesk 3.5.1](https://github.com/Dafenxz0/blooddesk/tree/v3.5.1) |
| --- | --- | --- |
| Hosts | Windows, Apple Silicon macOS, [Linux Wayland](https://github.com/LewisOrton/tailremote/blob/v2.6.1/linux/README.md) | Separate Windows and Linux CLI releases, X11 and Wayland support, experimental macOS app |
| Start and observe | `direct on`, `start`, `status`, `stop` | Foreground `host`, [`status --json`](https://github.com/Dafenxz0/blooddesk/blob/v3.5.1/src/main.blood#L487-L516) probes only the default port |
| Browser login | Worker signs in, client holds the session cookie | [Challenge and response over `/ws`](https://github.com/Dafenxz0/blooddesk/blob/v3.5.1/src/web.blood#L1475-L1505). Browser receives a session token |
| Media | Control rewrites HTTP session descriptions and relays WebRTC packets | Binary WebSocket signaling for WebRTC, or video on the same socket |
| Distribution | AGPL-3.0, installed separately | MIT, upstream describes its crypto as unaudited |

This experiment uses `tcp.open`. It lacks the scoped `screen.open` permission and Control's per-view URL protection. The [host listens on all interfaces](https://github.com/Dafenxz0/blooddesk/blob/v3.5.1/src/net.blood#L1199-L1205). Never reuse this test PIN or expose the fixture on a real network. The loopback HTTP/WS path relies on Control to encrypt traffic between peers.

[BloodDesk's published comparison](https://github.com/Dafenxz0/blooddesk/blob/v3.5.1/README.md#blooddesk-vs-tailremote) uses a lossy UDP path on Windows. Control's ordered streams behave differently under packet loss.
