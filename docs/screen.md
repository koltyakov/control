# Live screen

[README](../README.md) · [Protocol](protocol.md#live-screen) · [Tunnels](tunnels.md) · [Desktop automation](desktop.md) · [Browser](browser.md)

`control screen view` opens a worker's real desktop in a browser on your computer, with keyboard and mouse input. The worker chooses the capture program. BloodDesk is the default for new setups. TailRemote remains available. Control carries the page and video over its existing connection to the worker, including through the gateway relay.

This is for people. To let an AI agent operate a desktop, use [desktop automation](desktop.md).

## BloodDesk setup

Build and install the [loopback-only BloodDesk 4.1.0 CLI](../examples/blooddesk/README.md) on the worker. The stock release lacks a loopback flag. If you used v3, update the worker and rebuild the CLI together. Control does not bundle either host. Run the node as the signed-in desktop user, add this setting and restart the idle node:

```json
{
  "screen": {
    "cli": "/home/andrew/.local/bin/blooddesk-control"
  }
}
```

Set `screen.backend` explicitly to `blooddesk` or `tailremote` to override detection. Without it, `tailremote`, `tailremote.com` and `tailremote.exe` select TailRemote regardless of case. Set `tailremote` explicitly for an existing wrapper with a different name. Omitting `screen` disables sharing.

BloodDesk uses `screen.port` or 21118 on worker loopback. One viewer can connect at a time. Video, optional audio and input use a WebSocket. Shell, files, clipboard and session takeover are disabled. On GNOME, approve the monitor and allow remote interaction when prompted. If the portal lacks ScreenCast or RemoteDesktop, check the user session and installed portal backend.

## TailRemote setup

TailRemote supports macOS, Windows and Linux with Wayland. Its [README](https://github.com/LewisOrton/tailremote#readme) lists the versions and desktop environments. It is licensed under AGPL-3.0. Control does not include, download or update it.

1. Install TailRemote on the worker and give it the permissions that it asks for, such as Screen Recording and Accessibility on macOS.
2. Add the absolute path of its executable to the worker's node profile:

   ```json
   {
     "screen": {
       "backend": "tailremote",
       "cli": "/Applications/TailRemote.app/Contents/MacOS/TailRemote"
     }
   }
   ```

   The Linux packages install `/usr/bin/tailremote`. On Windows, use `C:\\Program Files\\TailRemote\\tailremote.com`. If you changed the port of TailRemote's Direct listener, also set `screen.port`. The default is 7444. TailRemote does not accept 7443 and 17581, which it uses itself.
3. Restart the node while it is idle.

The node must run as the user whose desktop you want to see. In a Hybrid installation, that is the User context.

## Share and open a screen

```sh
control screen host worker
control screen view worker
```

`host` checks status first. It starts BloodDesk or runs `tailremote direct on` and `tailremote start` if needed. `view` prints a URL such as `http://127.0.0.1:52100/open/...`. Open it in a browser on the same computer. The view lasts until you press Ctrl+C. Use `--listen 127.0.0.1:17444` for a fixed port.

`view` never starts a host. Closing a view leaves the host running. BloodDesk supports `status`, `start` and `stop`. The node owns the foreground process and stops it on shutdown. To stop sharing:

```sh
control screen run worker -- stop
```

For TailRemote only, follow that with `control screen run worker -- direct off`. TailRemote survives node restarts and can start again at login. If Direct remains enabled, sharing resumes then.

`control screen run` passes any other command to the TailRemote CLI, for example `status`, `display add` or `update`. It refuses `up` and `panel`, which run in the foreground, and `direct token`, which prints the access code. On a Windows worker it also refuses commands that TailRemote does not know, including `--version`, because TailRemote would open its window instead of returning an error.

## With an AI client

Ask your agent to show you a screen, for example "Show me the screen of `office`". The agent reads the `screen` topic of `control_guide`, then uses `control_screen_view` and gives you the URL. It operates the host through `control_call` with the `screen.run` capability. `control_forward_stop` closes the view.

Agents are told to ask before they start sharing. While you operate the desktop, an agent should pause its own work on it.

## Security

Whoever holds a view has full control of that desktop, so these limits apply:

- The worker opts in through its own configuration. A restricted caller needs permission for `screen.open` to view and `screen.run` to operate the CLI. `tcp.open` alone reaches the listener on port 7444 as well, but TailRemote then asks for an access code.
- A `screen.open` caller cannot choose a host or HTTP port. BloodDesk rejects the UDP media channel. TailRemote video can use any port from 1024 of the worker itself, and only packets that look like WebRTC pass.
- The worker sets a fresh BloodDesk PIN in the host environment, discards CLI output and signs in locally. It ignores saved and inherited BloodDesk passwords. The native PIN and session token stay on the worker. The Control client receives a separate proxy cookie. Only the viewer page and its `/ws` connection are available.
- The view listens on loopback only. Its URL contains a random secret and admits any browser on your computer until the view ends. Requests from other websites and other local ports are refused.
- Browsers send the cookie of a view to every port on `127.0.0.1`. On a computer that you share with other users, do not open their local servers in the same browser while a view is open.
- The worker signs in to TailRemote by itself. TailRemote's access code never leaves the worker, and `screen.run` masks it in its output. The TailRemote session stays in the client process and is not given to the browser.
- [Leases](protocol.md) do not block a view, and a view does not block a lease, as with TCP tunnels. You can watch and take over a desktop while an agent holds the worker. Input from both then mixes, and TailRemote may resize a virtual display when you open the page. An agent must look at the desktop again before it continues.
- The browser's network addresses are removed before the worker sees them, so TailRemote cannot contact the browser outside of Control.

`direct on` has an effect beyond Control: TailRemote then listens on **every network interface of the worker**. Its access code protects that listener, but on an untrusted network you should also block port 7444 in the worker's firewall. Control reaches the page over loopback. Video goes through one of the worker's own addresses, but does not leave the worker that way.

Control does not record or mask what the screen shows. TailRemote's page can also transfer files, read and write the clipboard, and install TailRemote updates.

## How it works

For BloodDesk, the worker serves the prepared page on an authenticated loopback proxy. It opens two encrypted v4 sessions, one with the host and one with the browser. The page receives a separate random secret for the browser session. The worker decrypts messages, filters them to screen, audio and input traffic, then encrypts them for the other side. Control also encrypts the stream between peers. See the [isolated browser test](../tests/compose/blooddesk/README.md).

### TailRemote media

TailRemote's page is ordinary HTTP, but its video is WebRTC over UDP, which a TCP tunnel cannot carry.

1. The client opens a loopback listener and signs in through the worker.
2. The listener forwards each HTTP request to `127.0.0.1:7444` on the worker, on a `screen.open` stream.
3. When the page starts a session, the client replaces the addresses in TailRemote's answer with those of local UDP sockets.
4. The browser sends its media to these sockets. The client passes the packets to the worker on another `screen.open` stream, and the worker sends them to TailRemote.

The browser and TailRemote still encrypt the media end to end. Control sees only encrypted packets, and encrypts them again between client and worker. Both [direct connections and the gateway relay](streaming.md) work.

The local sockets are bound to loopback and to up to three of this computer's own network addresses, because Firefox does not combine a network address with loopback. They ignore packets from other computers.

## Limits

- Control's streams are reliable and ordered. When the network loses a packet, later packets wait for it, which shows as a short freeze instead of a broken picture. If a stream cannot keep up, Control drops packets, and TailRemote lowers its bitrate.
- A busy screen can use several Mbps. Over the relay, that traffic passes the gateway.
- One client process holds at most 32 forwards, including views. Each TailRemote view relays up to eight media sessions. A relay closes after a minute without packets from a browser.
- TailRemote serves one viewing device at a time, and takes every view for a device of its own, also on the same computer. Opening the screen in a second view therefore ends the session in the first, whose page then offers to reconnect.
- `view` needs an account login. Explicit local API routing and retained tunnels do not support it.
- In Vault mode, the broker holds the view, as it does for other forwards.

This was verified with TailRemote 2.6.0 on Linux with Sway, viewed from macOS with Chrome 159, Firefox 157 and WebKit 27.2, and on Windows 11 with an AMD graphics card, viewed with Chrome. Both used direct connections and the relay. TailRemote hosts on macOS have not been tested with Control yet.

## Troubleshooting

| Message or symptom | What to do |
| --- | --- |
| `live screen access is not configured on this worker` | Set `screen.cli` and restart the node |
| `TailRemote is not running`, `Direct listener is off` or `does not answer` | Run `control screen host NODE` |
| `Timed out waiting for TailRemote host to update Direct Network settings` | On Windows, a running TailRemote asks for an administrator on the worker's own screen before it changes its listener. Run `control screen run NODE -- stop`, then `control screen host NODE` |
| `has no network address to share` | Connect the worker to a network. On macOS and Windows, TailRemote prints its access code only as part of a share link |
| `Direct listener uses port N` | Set `screen.port` to N, or stop TailRemote and run `control screen run NODE -- direct on --port 7444` |
| `refused the sign-in with HTTP 429` | Wait a minute. TailRemote limits failed attempts |
| The page loads, but the picture does not | Look at `lastError` in `control_forward_list`, which shows when Control could not reach TailRemote or lost a video stream. Errors from TailRemote itself appear in the page. Also check TailRemote's own permissions with `control screen run NODE -- status` |
| `open the address that Control printed` | Use the complete URL, including `/open/...`. A new view has a new URL |
