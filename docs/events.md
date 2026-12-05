# Events, subscriptions and monitors

[README](../README.md) · [Authority and delegation](delegation.md) · [Protocol](protocol.md#events) · [Worker-local secrets](secrets.md)

A worker can record that something happened, and another worker can react to it, without an orchestrator being online at that moment. For example, one machine notices that its VPN dropped, and another machine, which holds the Telegram bot token, sends the message.

An event is data, never an instruction. The worker that records it cannot choose what another worker does about it. An orchestrator decides that in advance, separately on each machine:

| Piece | Lives on | Meaning |
| --- | --- | --- |
| Event log | Source | A bounded journal on the disk of every node. The node where an event was recorded is its source |
| Share | Source | A standing permission to read events of certain types, for named workers, the whole fleet or the [web console](#show-events-in-the-web-console) |
| Subscription | Consumer | A standing rule on the node that reacts: which events, from which source, and the one exact action to run |
| Hint | Gateway | A notice to the fleet that a source has new events. It carries no event |
| Monitor | Source | A probe that a node runs periodically, recording an event when the observed state changes |

The consumer pulls. After a hint it reads the source's log, the source checks its shares, and the consumer starts its own stored action. No request from the source ever starts work on the consumer, so a compromised source can at most send false events to rules that already exist. The existing rule that [workers cannot execute anything on each other](delegation.md) without an instruction grant is unchanged.

## Send a Telegram message when a VPN drops

Two workers take part. `gatehouse` is connected to the VPN. `notifier` can reach Telegram and holds the bot token. Run the commands from a logged-in orchestrator, except where stated.

### 1. Store the token on the consumer

From your own terminal, not through an AI tool:

```sh
control secrets set telegram.bot-token --use exec --node notifier
```

The [use policy](secrets.md#restrict-where-a-secret-can-be-used) `--use exec` limits the token to commands on that worker. Telegram puts the token into the URL path, and `http.request` resolves secrets only into headers, so this action has to be a command.

### 2. Put a small script on the consumer

Save this on `notifier` as `/opt/notify/telegram.py`:

```python
import json, os, sys, urllib.error, urllib.request

event = json.load(sys.stdin)
data = event.get("data", {})
source = event["source"]["name"] or event["source"]["id"]
text = f"VPN on {source} went from {data.get('from')} to {data.get('to')} at {event['time']}"

request = urllib.request.Request(
    f"https://api.telegram.org/bot{os.environ['TELEGRAM_TOKEN']}/sendMessage",
    data=json.dumps({"chat_id": os.environ["TELEGRAM_CHAT"], "text": text}).encode(),
    headers={"Content-Type": "application/json"},
)
try:
    urllib.request.urlopen(request, timeout=20).read()
except urllib.error.HTTPError as error:
    sys.exit(f"Telegram answered HTTP {error.code}")
```

It reads the event from stdin and the token from its environment. The token never appears in a process argument, the subscription or the task record. The script treats the event as text to send and evaluates none of it.

### 3. Monitor the VPN on the source

```sh
control monitor set gatehouse '{
  "id": "vpn",
  "type": "vpn.down",
  "probe": {
    "capability": "exec.run",
    "args": { "command": "ping", "args": ["-c", "1", "-W", "2", "10.20.0.1"] },
    "timeoutSeconds": 10
  },
  "intervalSeconds": 30,
  "stableCount": 2,
  "from": "ok",
  "to": "fail"
}'
```

Use any command that exits with 0 while the VPN works, such as a `ping` of an address that only answers through it. Arguments differ between operating systems; these are for Linux. `stableCount` waits for a second failed probe, so one lost packet does not send a message.

If `gatehouse` reaches its gateway only through this VPN, the monitor still notices the loss if the gateway allowed it within the last hour. The event then stays on `gatehouse` until the VPN is back. Give the subscription below a `maxAgeSeconds` that covers such an outage, and read [when the gateway is unreachable](#when-the-gateway-is-unreachable).

### 4. Subscribe on the consumer

```sh
control event subscribe notifier '{
  "id": "vpn-down-telegram",
  "source": "gatehouse",
  "types": ["vpn.down"],
  "match": { "monitor": "vpn" },
  "cooldownSeconds": 60,
  "action": {
    "capability": "exec.run",
    "args": {
      "command": "python3",
      "args": ["/opt/notify/telegram.py"],
      "env": { "TELEGRAM_CHAT": "-1001234567890" },
      "envSecrets": { "TELEGRAM_TOKEN": "telegram.bot-token" }
    },
    "timeoutSeconds": 30
  }
}'
```

The command first creates a share on `gatehouse` that lets `notifier` read `vpn.down`, then stores the rule on `notifier`. The output names both, with their IDs and states.

### 5. Try it

Record the same kind of event by hand instead of disconnecting the VPN:

```sh
control event emit vpn.down '{"monitor":"vpn","from":"ok","to":"fail"}' --node gatehouse
control event subscriptions notifier
control task get notifier TASK_ID
```

`subscriptions` shows `fired: 1` and the `lastTaskId` to use in the last command. `fired` means that the task was accepted. Whether the message was sent is in the task's state and output.

### Call a webhook instead

When the service takes its credential in a header, `http.request` needs no script:

```sh
control secrets set ops.webhook-token --use http --host hooks.example.com --node notifier
control event subscribe notifier '{
  "id": "vpn-webhook",
  "source": "gatehouse",
  "types": ["vpn.*"],
  "action": {
    "capability": "http.request",
    "args": {
      "url": "https://hooks.example.com/control",
      "headerSecrets": { "Authorization": { "secret": "ops.webhook-token", "prefix": "Bearer " } }
    },
    "timeoutSeconds": 30
  }
}'
```

Control sends a `POST` with the event as its JSON body. An `http.request` task succeeds with any HTTP response, including an error status, so check `status` in the task's result.

### Show it in the web console

If it is enough to see the event the next time you look, it needs no token, script or subscription. Share the type with the [web console](#show-events-in-the-web-console):

```sh
control event share gatehouse '{"id":"console","types":["vpn.*"],"console":true}'
```

### Remove it again

Subscriptions, shares and monitors stay until you remove them or until their `expires` time:

```sh
control event unsubscribe notifier vpn-down-telegram
control event unsubscribe notifier vpn-webhook
control monitor remove gatehouse vpn
```

`unsubscribe` also removes the share that `subscribe` created.

## Record events from scripts

Run `control event emit TYPE [JSON|@file]` on a worker to record an event on that machine's own node. It uses the node's local API and the selected profile's token, so run it as the account that owns the profile, or name the profile with the global `--config`. No account login is involved. `--node NAME` uses your account login to record the event on another machine.

```sh
#!/bin/sh
if /opt/backup/run; then
    control event emit backup.done '{"host":"db1"}' --id "backup-$(date +%F)"
else
    control event emit backup.failed "{\"host\":\"db1\",\"status\":$?}"
fi
```

A type has 1 to 8 dot-separated segments of lowercase letters, digits, `_` and `-`. Each segment has at most 32 characters and starts with a letter or digit, and the whole type has at most 96. `control` and everything below `control.` are reserved. Data is optional and must be a JSON object of at most 16 KiB. Put larger content into a file or artifact and refer to it. Never put a credential into an event. The log is unencrypted, and every reader of the type sees the data.

The node sets the sequence number, time and source. `emit` returns after the event is synced to disk.

`--id` makes a repeated `emit` harmless while the node still retains the first event. The node then returns the stored event, or refuses with `event_conflict` if the type or data differ. After the first event left the log, the same ID is a new event and subscriptions act on it again. Without `--id`, the command chooses a random ID and names it in the error if the reply is lost. Read the node's recent events before emitting again in that case.

A node accepts 60 events at once and then one per second, counted over all callers and its monitors. Beyond that it refuses with `event_rate_limited` and stores nothing.

### Chains of events

An action can itself emit an event, and that event can start another action. Every event counts how many events led to it. `control event emit` takes this depth from `CONTROL_EVENT_HOPS`, which Control sets for `exec.run` actions, and a node refuses an event deeper than 4 with `event_loop`. A script that calls `events.emit` in another way has to pass `hops` on itself. Otherwise only cooldowns, hourly budgets and the rate limit bound a loop.

## Read and follow events

```sh
control event read gatehouse --max-age 1h --type 'vpn.*'
control event read gatehouse --cursor CURSOR
control event follow --type 'vpn.*'
control event follow --node gatehouse --json
```

`read` returns one page from one machine. With neither `--cursor` nor `--max-age` it returns no events, only the cursor of the current position. A type filter is an exact type, `prefix.*` for everything below a prefix but not the prefix itself, or `*`.

A cursor is an opaque position. Pass the returned one to the next read. It also moves past events that the filter left out. `hasMore` means that another page is ready. `truncated` means that the node no longer has every event after your cursor, because they left retention or because the log was replaced. Check the real state of whatever you follow in that case, because some events are gone.

A log keeps at most 4,096 events, 8 MiB and 90 days, whichever limit it reaches first. The oldest events go first.

`follow` prints events from several machines as they happen, until you interrupt it. Without `--node` it covers the machines of the fleet that support events, up to 256. It leaves out [Hybrid System companions](installation.md#hybrid-user-and-system-contexts), which you have to name. It reports on stderr how many machines are offline, unsupported or unreadable, so do not read silence from those as "nothing happened". An offline machine keeps its place, and `follow` catches up when it returns.

On exit `follow` writes `cursor VALUE` to stderr. With `--json` it prints one object per line, each with the cursor to continue after it. A script that saves the cursor only after handling a line sees every retained event at least once:

```sh
control event follow --type 'backup.*' --json --cursor "$(cat cursor 2>/dev/null)" |
while IFS= read -r line; do
    handle-backup-event "$line" || break
    printf '%s\n' "$line" | jq -r .cursor > cursor
done
```

The first run has no saved cursor and starts at the current position.

Events come from other machines. `follow` and the other event commands escape control characters before printing, but a script must not evaluate the content.

## Show events in the web console

An event can be a plain notification for you. Nothing has to run for that, so it needs no subscription. Share its type with the fleet owner's [web console](console.md) instead:

```sh
control event share gatehouse '{"id":"console","types":["vpn.*","notice.*"],"console":true}'
control event emit notice.backup '{"title":"Backup finished","message":"db1, 42 GB","level":"info"}' --node gatehouse
```

The bell in the console's header counts unread notifications. The **Events** page lists them with their data. Every machine needs a share of its own. An event outside these shares never reaches the console, and a type can also be shared with workers or start a subscription.

Three optional fields of the event's data decide how it looks. Everything in them is shown as plain text:

| Field | Meaning | Without it |
| --- | --- | --- |
| `title` | One line, at most 120 characters | The event type. A monitor puts its own `title` here |
| `message` | At most 500 characters | For an event of a monitor, the change, such as `ok → fail` |
| `level` | `error`, `warning` or `info` | `warning` for a monitor that changed to `fail`, otherwise `info` |

A new `error` or `warning` also shows a short message at the bottom of the open console.

The console reads the source's log when you look, so some limits follow:

- **Nothing arrives while no console is open.** Use a [subscription](#send-a-telegram-message-when-a-vpn-drops) that sends a message for anything urgent.
- **An offline machine shows nothing new.** What it records meanwhile appears after it reconnects, while the log still has it. To hear that a machine lost its connection, let another machine monitor it.
- History lasts as long as the log, at most 4,096 events, 8 MiB and 90 days. Removing the share ends access to all of it.
- Each browser remembers for itself what was read and cleared.

### Desktop notifications

Switch on **Desktop notifications** in the bell's menu to hear of new errors and warnings while the console is in the background. The browser asks for permission once. The setting belongs to this browser and login, and is off at first. It needs a desktop browser.

A notification shows the event's title and the machine's name, never its message or data. Your system may still show it on a locked screen and keep it in its history. Several new alerts share one notification. Of several console tabs only one shows it, and none does while a console tab is in front, where a short message appears instead. Clicking it opens the event.

A console tab has to stay open and signed in. Browsers slow background tabs down, so an alert can take about a minute, and a tab that the browser suspended shows nothing. With the setting on, a background tab keeps reading, which counts as activity. Its [session](console.md#credentials-sessions-and-limits) then lasts up to the full 7 days instead of ending after 24 idle hours.

### Clear notifications

The ✕ of a notification clears it, **Clear all** clears everything, and with a filter **Clear shown** clears what is listed. You can undo it for a few seconds. Read notifications also leave the list by themselves once the event is 30 days old. Choose 1, 7, 30 or 90 days below the list. Unread ones stay until you read or clear them, or their log drops them.

Both only tidy the list in this browser. They delete nothing on the machine, because subscriptions and other readers use the same log, and they change nothing in another browser. The log removes events by its own limits. To end access to them in the console, remove the share.

The console needs the machine's permission as well as the share: its `allow` rules have to let account clients use `events.read`. The machine must be enabled and reach its gateway over HTTPS, or over loopback HTTP for development. A [fleet lock](#the-fleet-lock) does not apply to these reads. Only the owner's signed-in browser can make them, and no access key can, not even the one that created the share. A System companion of a Hybrid machine needs a share of its own.

The gateway never holds readable events. It knows where each machine's newest shared event stands, and passes on pages that the machine encrypted for one request of one browser. This keeps event content out of the gateway's traffic, storage and logs. It does not protect you from a compromised gateway, which delivers the console's JavaScript. See [the route](protocol.md#events) and [D214](decisions.md#d214-console-shares-and-sealed-browser-reads).

## Share events with other workers

An account client with permission for `events.read` sees every event on a node, as does that node's local API. Another worker sees nothing until a share on the source covers it. `control event subscribe` creates the share it needs, so manage shares directly only when several consumers use the same events:

```sh
control event share gatehouse '{"id":"vpn-status","types":["vpn.*"],"readers":["notifier"]}'
control event share gatehouse '{"id":"public","types":["status.*"],"fleet":true,"expires":"2027-01-31T00:00:00Z"}'
control event shares gatehouse
control event unshare gatehouse vpn-status
```

| Field | Meaning |
| --- | --- |
| `id` | 1 to 64 letters, digits, `_` or `-`. Generated when omitted |
| `types` | 1 to 16 exact types, `prefix.*` or `*` |
| `readers` | 1 to 64 workers. The client turns names into stable machine IDs, so a rename changes nothing, and a replacement machine with the old name gets no access |
| `fleet` | `true` admits every enrolled worker of the fleet, including later ones |
| `console` | `true` shows the events in the fleet owner's [web console](#show-events-in-the-web-console), and admits no worker |
| `expires` | Optional absolute time in RFC 3339. There is no idle expiry |

Use exactly one of `readers`, `fleet` and `console`.

A share with workers permits `events.read` for the listed types and nothing else. It does so even when the node's `allow` rules are empty, like an artifact grant. It never admits a client session.

A reader sees the type and data of shared events only. It also sees the log's `epoch`, `head` and the sequence numbers, which count all events on that node. It can therefore tell how many events the source recorded and whether the log was replaced, but never the type or data of an event outside its shares.

Removing a share takes effect at once, also for a read that is waiting. Any account client that the node's `allow` rules permit can list and remove every share. Only the owner that created a share can replace it.

Every accepted write gives a share a new `revision`, even one that repeats it. To change a share only if nobody else has, put `"ifRevision": "REVISION"` into the definition, or `"ifRevision": "absent"` to require that the listing shows no share with this ID. The node then refuses with `event_share_conflict` instead of overwriting.

### Managed shares

Each subscription to a named source gets a share of its own on that source. Its ID is `sub-` followed by 24 hexadecimal digits derived from the consumer and the subscription, and its only reader is the consumer. `subscribe` creates it, adapts its types and expiry when you replace the subscription, and moves it when the source changes. It writes the share every time, even when nothing about it changes, so that your current key answers for it under a [fleet lock](#the-fleet-lock). `unsubscribe` removes it. The client refuses to create or replace a share with the `sub-` prefix by hand, but lists and removes it like any other.

Both commands first read the subscription and its share. They change nothing if a list is unusable: it cannot be decoded, it has one of these records twice, incomplete or without a usable revision, or the share names other readers than this consumer. They then change each record only if it is still as they read it. If someone else changed one of them meanwhile, the command stops with `event_subscription_changed` or `event_share_conflict`, changes nothing more and exits with an error. They also check every reply. The reply to a write has to describe exactly the record that was sent, with a new revision. The reply to a removal has to say whether there was a record. If a list or reply is not usable, for example because the node runs an older version, the command stops with `event_reply_invalid` and changes nothing more. After a change it is then not certain what was stored. If it was a list at the start, nothing was changed, although the outcome is `unknown` here too, and the message says so. If it was the reply to the removal of the subscription, its share stays, and the result names it. Upgrade the node and look at the records on both machines before you repeat the command.

`unsubscribe` therefore keeps the rule if the source returns an unusable list, or if somebody changed the managed share to name other readers. For a share that was changed, the `detail` names the `control event unshare` command that removes it. Then repeat `unsubscribe`. A source that is offline does not prevent it. If a source's whole list stays unusable, remove the rule directly, and the share with `control event unshare`:

```sh
control call notifier events.unsubscribe '{"id":"vpn-down-telegram"}'
```

Subscription and share are on two machines, so a command can also succeed on one and fail on the other. The result gives each its own `state` and says when it was `observed`. It is not necessarily the present state, since others can change both at any time.

| State | Meaning |
| --- | --- |
| `created`, `replaced`, `updated`, `removed`, `absent` | As the words say. `replaced` is a subscription, `updated` a share |
| `rewritten` | The share was stored again as it was, now under your key. After a refused replacement, it is as it was before that |
| `widened` | The share covers more than the subscription needs, because the command did not get to narrow or restore it |
| `kept` | The share is as it was before |
| `refused` | Nothing about the subscription changed |
| `changed` | Someone else changed the record. `lastState` is what the command had seen before |
| `unknown` | A reply was lost or did not confirm the change, or the record could not be read, so the state is not known. List the subscriptions on the consumer and the shares on the source before you decide. Repeat the command with the same `id`, not with a new one |

One share has one expiry for all its types. When you replace a subscription, its share therefore covers the types of both definitions until the later of the two expiries, for as long as the command runs. Then the command narrows it to the new definition. If the node refuses the new definition, the command restores the former types and expiry, or removes the share if those had expired. It changes the share only if nobody else did meanwhile. If the command is interrupted, or a reply is lost, the share can stay that wide.

A share with a `detail` may still grant more than it should. The text says what to run. If the reply to the write that narrows a share is lost, the command stops there. When you moved the subscription, its former share then stays too. If only the reply to the removal of a share is lost, the subscription itself was changed or removed as you asked. The share is then `unknown`, and its `detail` says what to check. The CLI exits with an error whenever a share has a `detail`. MCP returns such a result as a success.

When two people move the same subscription to different sources at the same time, one of them wins. The other command has by then created a share on its own new source. It leaves that share alone, because the subscription that won may use it, and names it in `detail` with the exact `control event unshare` command. Run that unless the current subscription uses the share.

`--no-share` creates no managed share. Use it when a share of your own already covers the types.

## Subscribe a worker to events

`control event subscribe NODE JSON|@file` stores a rule on `NODE`. Repeating it with the same `id` replaces your own rule and keeps its position and counters. Unknown fields are refused, so a misspelled limit cannot silently fall back to its default.

Every accepted write gives the rule a new `revision`, even one that repeats it. Pausing and resuming do not. To replace only the definition that you looked at earlier, add its revision as `"ifRevision": "REVISION"`, or `"absent"` to require that the listing shows no rule with this ID. If the rule is in another state, the command changes nothing and fails with `event_subscription_changed`. An expired rule stays in the listing until somebody removes it or its place is needed. Another owner can take over its ID.

| Field | Default | Meaning |
| --- | --- | --- |
| `id` | Generated | 1 to 48 letters, digits, `_` or `-`. IDs on one node must differ by more than letter case |
| `source` | Required | One machine by name or ID, or `*` for [every other machine that shares the types](#subscribe-to-every-source) |
| `types` | Required | 1 to 8 exact types, `prefix.*` or `*` |
| `match` | None | Up to 8 top-level fields of the event's data that must equal a string, number or boolean. Numbers are equal when their decimal values are, so `0.1` matches `0.10` and `1e-1` |
| `action` | Required | `capability`, its `args` (at most 64 KiB) and `timeoutSeconds`, 1 to 3600, default 300 |
| `maxAgeSeconds` | 600 | 1 to 86400. An older event starts nothing |
| `cooldownSeconds` | 0 | 0 to 86400. Time after a started action in which further events are skipped |
| `maxPerHour` | 60 | 1 to 3600 started actions in the current minute of the clock and the 60 minutes before it. Further events are skipped |
| `disabled` | `false` | Creates the rule paused |
| `expires` | None | Absolute end in RFC 3339, checked when a task is accepted. Tasks accepted before it run to their end |

Events from before the subscription was created start nothing. Replacing a rule with one that names another source counts as a new start.

Both limits use the event's age on the source's clock. The source returns its current time with every page of events, so the clocks of the two machines can differ. Two cases remain. A source with an older version does not return its time, and the consumer then compares the event's time with its own clock. And if the source's clock is set forward or back after it recorded an event, the event looks older or younger by that amount. An event dated more than a minute after its source's current time has no known age and counts as `expired`. `time` in the delivered event is always the source's clock.

`maxAgeSeconds` decides what happens after an outage. A consumer that was offline for an hour reads what it missed, and with the default of ten minutes ignores most of it. Keep it short for "the VPN just dropped", and raise it for "a backup is ready to copy".

### How the event reaches the action

The action is fixed when you create the rule. There are no placeholders, and nothing in an event can change the command, arguments, URL, headers or secret references.

- `exec.run` gets the event as one JSON document on stdin, and as the environment variables `CONTROL_EVENT_ID`, `CONTROL_EVENT_TYPE`, `CONTROL_EVENT_TIME`, `CONTROL_EVENT_SOURCE` (machine ID), `CONTROL_EVENT_SOURCE_NAME`, `CONTROL_EVENT_SUBSCRIPTION` and `CONTROL_EVENT_HOPS`. The action cannot set `stdin`, `stdinSecret` or any of these variables itself. Other `env` and `envSecrets` entries work as usual.
- `http.request` gets the same document as its body. The method defaults to `POST`, and `Content-Type: application/json` is added unless the action sets it. An action that has its own `body` is sent unchanged, without the event.
- Every other capability runs with its fixed arguments and does not see the event.

```json
{
  "id": "aae7c2dd4cf2f761d9dca05c42fbbffb",
  "type": "vpn.down",
  "time": "2026-12-04T07:13:40.674104Z",
  "seq": 1,
  "source": { "id": "696473c2591dfa75...", "name": "gatehouse" },
  "data": { "detail": 1, "from": "ok", "monitor": "vpn", "since": "2026-12-04T07:13:20.687985Z", "to": "fail" },
  "subscription": "vpn-down-telegram",
  "hops": 1
}
```

`data` is absent when the event has none. `source.name` and `CONTROL_EVENT_SOURCE_NAME` are only for display. The consumer uses the name it last knew and asks nobody for it. After a machine was renamed, events can carry the old name until something else on the consumer looks that machine up. The name is empty if the consumer knows none, so fall back to `source.id` as the script above does. For a node's own events it is the name from its configuration if the node knows no other.

Each event that passes the rule becomes a normal tracked task on the consumer, owned by the orchestrator that created the rule. Its ID is `evt-`, the subscription ID and 24 hexadecimal digits. Inspect it with `control task get` and `control task logs`. It waits for execution slots, counts against the node's task limits and is retained like every other task.

### What an action can run

The capability must exist on the consumer, and the creator needs permission for both `events.subscribe` and the capability, exactly as for `tasks.start`. These are refused:

- `peers.call`, `workflow.run` and `network.wake`, because they reach other machines. An action runs on its own node only. It has no caller whose authority could be checked elsewhere, and a standing rule that could start work across the fleet would be the ambient permission that instruction grants exist to avoid.
- Methods below `tasks.`, `events.`, `monitors.`, `access.`, `leases.` and `artifacts.`, because they change Control's own state and authority.

An action has no artifact inputs, declared outputs or lease ID.

An `exec.run` action still runs with the node's OS permissions, like every command. It gets no Control authority on other machines.

### Subscribe to every source

With `"source": "*"` a rule reacts to every other machine that shares matching events with the consumer. It creates no shares. Create a `fleet` share, or one that names the consumer, on each source.

Such a rule depends on hints, as described under [delivery](#what-is-guaranteed). It keeps positions for the 256 most recently used sources. A source with an event that waits keeps its place. If all 256 have one, the rule ignores other sources until a place is free, and then follows them from their next hint. A wait ends at the latest when the event is older than `maxAgeSeconds`, also if its source is gone. The consumer checks that about every five minutes. The consumer also schedules at most 256 sources at a time that no rule names. With more than that, a rule that waits with an event of one of them can lose its next try. It then continues at that source's next hint, or when the consumer reconnects to the gateway. It does not include events of the node it runs on.

### React to a node's own events

A rule can name its own node as `source`. The node then reads its log directly and needs no share:

```sh
control event subscribe gatehouse '{"id":"restart-vpn","source":"gatehouse","types":["vpn.down"],"action":{"capability":"exec.run","args":{"command":"/opt/vpn/restart"}},"cooldownSeconds":300}'
```

### Pause, resume and remove

```sh
control event pause notifier vpn-down-telegram
control event resume notifier vpn-down-telegram
control event unsubscribe notifier vpn-down-telegram
```

| Operation | Who | Effect |
| --- | --- | --- |
| List | Any permitted account client | Every rule on the node with its counters, whoever created it |
| Pause | Any permitted account client | No further action starts. Accepted tasks continue |
| Resume | The creating owner, or the node's local API | Events that arrived meanwhile still run if they are within `maxAgeSeconds` |
| Replace | The creating owner | Takes effect at once, also for events that wait. An event that already started a task starts no second one. The counters go on |
| Remove | Any permitted account client | The rule and its position are gone. Its queued and running tasks are cancelled |

"Permitted" means an account client that the node's `allow` rules let use the method. Pausing and removing need no ownership because they only reduce what a machine does. Cancellation stops a running command. It cannot undo what the command already did. The tasks that a removed rule had started stay in the task history.

Once a pause, removal or replacement has returned without an error or `note`, the previous definition starts nothing more. The command waits for a task that is being accepted at that moment. The same holds when somebody else takes over the ID of an expired rule.

This wait normally takes milliseconds. It ends early if the request ends or the node stops, for example because a disk hangs. In both cases the node then looks at the record again and answers for its state at that moment:

| State of the record | Answer |
| --- | --- |
| As you requested, and the wait was complete | Success |
| As you requested, but the wait ended early | `event_step_pending`. A task that the earlier definition was starting may still appear once. Do not repeat the change |
| You created, replaced, resumed or paused it, and it was removed since | `event_subscription_not_found`, here with outcome `unknown` |
| Somebody else changed it since, so that your change does not hold any more | `event_superseded` |

Your change does not hold any more if a rule that you created, replaced or resumed was paused, if one that you created or replaced was changed again, if one that you paused was resumed or replaced, or if an ID was removed and created again. The message says which. Read the record before you do anything else.

The commands treat `event_step_pending` as success and put the node's message into a `note`. `subscribe` and `monitor set` first read the record back, and fail if that does not confirm it. `event_superseded` is an error. After it, `subscribe` and `unsubscribe` report the rule as `unknown`, change nothing more and leave the shares as they are.

A pause or removal under an instruction grant that has ended is refused and changes nothing. Otherwise it takes effect before it is stored. If storing fails, the command reports `event_storage_failed` although the rule has stopped, and a restart of the node may bring the rule back. The same happens if the request ends or the node stops while another change is being stored, also when you remove a share. It is then not known whether the change was stored. Read the current record first. Repeat the command only if that is still the one that you want to change. For `events.unsubscribe` and `events.unshare`, put its `revision` into `ifRevision`.

A removed rule stays in the listing until its removal is stored, with the reason in `lastError` and an `expires` time equal to `created`, so that nobody takes it for a live one. Removed shares stay listed too, but are not marked. If someone else removes a rule while you remove it, your command still succeeds. Pausing or resuming a rule that does not exist fails with `event_subscription_not_found`, and removing it returns `removed: false`.

### Read the counters

`control event subscriptions NODE` adds a `state` to every rule:

| Field | Meaning |
| --- | --- |
| `fired` | Tasks that were accepted, whatever became of them |
| `skipped` | Events within the cooldown or over the hourly budget |
| `expired` | Events that are too old when the rule gets to them, also after having waited, from before the rule existed, or dated more than a minute ahead of their source's clock. Events already too old for every rule on that source are not read and not counted |
| `failed` | Events whose task the node refused for good: the disk is low, the task's record cannot be written, the node no longer has the capability, or the task ID belongs to a retained task with another specification |
| `denied` | Events for which the [fleet lock](#the-fleet-lock) refused the action, or the gateway rejected the node's own credential |
| `lastEventAt`, `lastTaskId` | The time of the most recent matching event, and the last task |
| `lastError` | Why a source cannot be read. Otherwise why an event of this rule waits, for example `waits: this node is leased`. Otherwise the last failure |
| `cursors` | The position read from each source |

The counters never decrease while the rule exists, also when you replace it. An event is counted once for each outcome. After a replacement, the new definition decides about unfinished events for itself, so such an event can be in two counters, for example `denied` for the old definition and `fired` for the new one.

None of the skipped, expired, failed or denied events is tried again. An event waits only while the node is leased, disabled, reserved for maintenance or stopping, while its task queue is full, or while a decision about the fleet lock is missing. It is in none of the counters yet.

## What is guaranteed

**An event starts the action of a rule at most once.** The task ID is derived from the source, its log and the event's sequence number. If the consumer stops between starting a task and saving its position, it reads the event again and finds the existing task instead of starting another. This holds as long as the consumer retains the task's record or [tombstone](protocol.md#bounded-task-results-and-recovery). That is far longer than a source retains events, unless you shorten it or delete the node's state.

**An action is never retried.** A failed command or a webhook that answered with an error stays failed. A task that was queued or running when the consumer stopped becomes `interrupted` and does not run again. If an action has to succeed eventually, let the command do its own retries within its timeout.

**An event can start nothing.** It is lost for a rule if it is older than `maxAgeSeconds` when the consumer gets to it, if it left the source's log first, if the log was replaced, if one of the limits above skipped it, or if the fleet lock refused the action. Use events to react quickly. Do not use them as the only record that work has to be done.

**Events of one source are handled in order.** Each rule decides about them by sequence number. Their tasks can overlap and finish in another order.

**A waiting rule holds up only itself.** If a rule cannot act on an event yet, it stays at that event, and the other rules for the same source go on, however far behind it is. When it can continue, it handles what it missed in order and takes turns with the others. Events that are older than its `maxAgeSeconds` by then count as `expired`. Only a gateway that [answers slowly or not at all](#when-the-gateway-is-unreachable) can delay the other rules, by at most a second for each rule that has to ask it and 64 seconds in total.

### When the consumer reads

A hint normally arrives within a second. A source sends the first one immediately and then at most one every 250 ms. Hints are best effort: the gateway drops them under load, and they are lost while either side is disconnected. The consumer therefore also reads a named source:

- when a rule for it is created, replaced or resumed;
- whenever the consumer reconnects to the gateway;
- about every five minutes.

A source also announces its newest position whenever it reconnects. A lost hint delays an action by about five minutes at most as long as both sides are connected, so keep `maxAgeSeconds` above that for anything that must not be missed. A rule with source `*` has none of these fallbacks for new events. It reads a source after a hint from it, so a missed event waits until that source's next event or reconnect. It goes on by itself only with events that already wait, also at once after it was resumed or replaced, or after the consumer reconnected.

| Situation | Behaviour |
| --- | --- |
| The source is offline | The consumer keeps its position and [tries again](#retries) later |
| The consumer restarts | Rules, positions, waiting events and counters survive. It reads what it missed, subject to `maxAgeSeconds`. Counters, cooldown and the hourly budget are exact in normal operation and across a clean restart, in which nothing is forgotten or counted twice. After a crash, or after the consumer's clock was set back, they are approximate: they may miss or count twice tasks from pages of events whose result was not stored. Those tasks still do not run twice |
| The consumer is disabled, or reserved for a managed update | It starts nothing and keeps its position. It normally continues within seconds afterwards |
| The consumer is leased, by anyone, or its task queue is full | The event waits, because an action cannot carry a lease ID. The rule normally continues within about five seconds after that ends |
| The gateway does not answer | A rule can continue for up to an hour or wait, [as described below](#when-the-gateway-is-unreachable) |
| The events are not shared, or the fleet lock allows no share | The consumer tries a named source again every 5 minutes |
| The source's log was replaced | The consumer starts over within `maxAgeSeconds` and notes in `lastError` that events may be missing |

### Retries

What is tried again, and when, depends on the reason:

| Reason | What waits | Next try |
| --- | --- | --- |
| The consumer cannot store its positions, for example because its disk is full | Every rule for every source, since the positions are in one file. No further event is begun after any failed write of that file until one succeeds. A task that is already being submitted still finishes | After 5, 10, 20, 40, 80 and 160 seconds, and then every 300 seconds, separately for each source |
| The source cannot be read | Every rule for that source | After 5, 10, 20, 40, 80 and 160 seconds, and then every 300 seconds. Every 300 seconds from the start if the source shares nothing with the consumer |
| The gateway gives [no decision](#when-the-gateway-is-unreachable) about the fleet lock | The rule, for that source | After the same times |
| The consumer is leased, disabled or reserved, or its task queue is full | The rules whose events have to wait | The consumer checks about every five seconds whether that has ended. It does not read the source for these rules meanwhile |

New hints do not shorten the first three waits. The consumer tries at once when it reconnects to the gateway, and when a rule that names the source is created, replaced or resumed. One case is left out: a source that cannot be read and that no rule names keeps its times after a reconnect.

Nothing else tells the consumer that a source can be read again, so it can notice that up to five minutes late. An event that waits expires through `maxAgeSeconds` like any other, so a rule with a small limit can miss an event that a lease held up. The events that wait are stored with the counters, also when the node stops. A disk that hangs can therefore delay the stop, as the write of monitor states already can. Only the times of the next tries are in memory, so after a restart every waiting rule tries again at once.

### When the gateway is unreachable

Before a rule acts, its node needs the gateway's decision whether a fleet lock allows the key that created the rule. That holds for every action and probe of rules that were created by an account client. The node asks even when no lock is configured, because only the gateway knows that. It uses an allowance for ten seconds without asking again. A refusal applies as soon as the node gets it, and a rejection of the node's own credential (HTTP 401 or 403) counts as a refusal.

The gateway gives no answer if the request fails or takes too long, or returns HTTP 408, 429 or 5xx, or a reply with status 200 that contains no valid decision. What happens then depends on the last allowance:

- **The gateway allowed the rule within the last hour.** The rule continues. The hour counts from the last time the gateway allowed it, not from the start of the outage. For a subscription, the gateway must have allowed the same source.
- **It did not.** A subscription leaves the event waiting. It [tries again](#retries), and at once when the node reconnects to its gateway, until the event is older than `maxAgeSeconds`. A monitor has an unknown reading. It records a change after the gateway answers again, if the state is still different then.

Any other status, such as HTTP 400 or 404, gives a rule no hour. The event waits, or the reading is unknown, but the last allowance still counts if the gateway becomes unreachable afterwards.

The node keeps the last allowance in memory, for one version of the definition. A refusal, a restart of the node, and replacing or resuming the rule clear it. Suspending the machine or changing its clock does not extend the hour. Setting the clock back by more than a second ends it.

A monitor needs a decision for every probe, so with an interval well below an hour it normally has a recent one. A subscription needs one only when an event is about to start its action. One that last acted more than an hour ago therefore waits.

A gateway that hangs or answers slowly costs time. A subscription waits at most one second for a decision, once for each read of its source, however many events that read brings. An answer that takes longer is remembered when it arrives, and the rule uses it at its next try. The other rules for the same source wait for that second too, so a read can be delayed by one second for each rule that has to ask. Rules from the local API never ask, but can wait behind others in this way. A monitor waits up to ten seconds and holds up no other rule. If the gateway refuses connections, there is no such delay.

The hour has a cost as well. If you withdraw an allowance, revoke a key or enable a lock, a node that reaches the gateway applies that to its own rules within ten seconds. A node that cannot reach the gateway does not learn of it. Its own rules can continue for up to an hour after the gateway last allowed them. To stop one sooner, pause or remove it through the node's local API, or stop the node.

Reading another machine's events has no such hour. The source refuses the read with `fleet_vault_unavailable`, and the consumer tries again. A subscription between two machines therefore usually waits for the end of the outage, and then handles the events that are still within `maxAgeSeconds`.

Rules created through the node's own local API do not ask, so they work for as long as an outage lasts. They need no earlier allowance either, and rules that wait for one do not hold them up beyond the second described above. Use them for a reaction that has to work without the gateway, such as restarting the connection to it. Run this on the machine itself, under the account that owns its profile:

```sh
control --api http://127.0.0.1:7331 monitor set '' '{"id":"uplink","type":"uplink.down","probe":{"capability":"exec.run","args":{"command":"ping","args":["-c","1","-W","2","192.0.2.1"]}},"from":"ok","to":"fail"}'
control --api http://127.0.0.1:7331 event subscribe '' '{"id":"uplink-restart","source":"gatehouse","types":["uplink.down"],"action":{"capability":"exec.run","args":{"command":"/opt/uplink/restart"}},"cooldownSeconds":300}'
```

The empty machine name selects the local node, and `source` names that same machine. These rules belong to the node. An account client can list, pause and remove them, but only the local API can replace or resume them.

A node that starts while its gateway is unreachable waits for it. Until then it runs no rules at all, not even these.

### Replaced and restored logs

A node that cannot read its log at startup moves the file aside as `events/log.jsonl.corrupt` and starts a new log. Consumers recognize that by the new epoch.

**Restoring an older copy of a log is not supported.** After restoring an old `dataDir`, delete `events/log.jsonl` before you start the node, which begins a new log. The node cannot detect a restore itself, because the epoch is in the restored file. It goes on with that epoch and assigns sequence numbers again that consumers have already seen.

Consumers limit the damage. They tell events apart by number, ID and time. If a consumer finds that the log ends before its position, or has another event in the place of one that it remembers, it starts over within `maxAgeSeconds`. An event that it already decided is then the same one, and is neither decided nor counted again. This is what can still go wrong:

- A new event does not start its action if its number already started a task for the rule and the consumer retains that task. The task ID contains the source, epoch and number, but not the event's ID. The event counts as `failed`, or the old task is taken for its own.
- Events can be counted again. A consumer remembers its last 128 decisions for each rule and source, and those about finished pages only until it restarts. No event starts a second task in this way.
- A consumer that reads after the restored log has grown past its position does not notice, and skips the events up to there.
- A rule with source `*` is not read regularly. If a source announces fewer events than the rule has seen, the consumer reads it once to confirm that. This read can be late or left out if the same announcement also has news for another rule that is further behind, or if many sources announce too few events at once.

## Monitor something periodically

A monitor runs a probe on its own node, turns the result into a state and records an event when the state changes.

```sh
control monitor set NODE JSON|@file
control monitor list NODE
control monitor pause NODE ID
control monitor resume NODE ID
control monitor remove NODE ID
```

| Field | Default | Meaning |
| --- | --- | --- |
| `id` | Generated | 1 to 48 letters, digits, `_` or `-` |
| `type` | Required | Type of the event to record, outside `control` |
| `title` | None | Display name for people, such as `Office VPN`. At most 120 printable characters. It is part of the event's data |
| `probe` | Required | `capability` (`exec.run` or `http.request`), `args` and `timeoutSeconds`, 1 to 300 and at most the interval, default 30 or the interval if that is shorter |
| `intervalSeconds` | 60 | 10 to 86400 |
| `state` | By capability | How a result becomes a state, see below |
| `from`, `to` | Any | Record an event only when leaving or entering this state |
| `stableCount` | 1 | 1 to 10 consecutive probes that must agree on a new state |
| `disabled`, `expires` | None | As for a subscription |

| `state` | Probe | `ok` | `fail` |
| --- | --- | --- | --- |
| `exit` | `exec.run`, default | Exit status 0 | Any other exit status |
| `stdout` | `exec.run` | The state is the first line of the output, trimmed, 1 to 128 printable ASCII characters | Any other exit status than 0 |
| `status` | `http.request`, default | Status 200 to 399 | Any other status, or no complete response: connection refused, DNS failure, timeout, or a body that broke off |

Everything else is an unknown reading. The node could not run the probe, the command timed out or was killed by a signal, the first line of the output is empty, too long or cut off, a secret was refused, the fleet lock denied the probe, or the gateway [gave no answer](#when-the-gateway-is-unreachable) and had not allowed the monitor within the last hour. An unknown reading never changes the state and never records an event, so a busy or misconfigured node raises no false alarm. It restarts the count for `stableCount`: the probes that agree on a new state have to be consecutive, without an unknown reading between them. `monitor list` shows the reason as `status.lastError` and counts it in `probeErrors`. Windows has no signals. A command that something else kills there can report an ordinary non-zero exit status, which reads as `fail`.

A URL with a port that no server can have is refused when you set the monitor.

The first known reading sets the baseline and records nothing. The state survives a restart, so a change that happened while the node was down is found by the first probes afterwards. Replacing a monitor keeps its state while the probe and `state` mode stay the same. Another probe starts from a new baseline.

The event has the origin `monitor:ID` and this data:

```json
{ "monitor": "vpn", "from": "ok", "to": "fail", "since": "2026-12-04T07:13:20.687985Z", "detail": 1 }
```

`title` is added if the monitor has one. `since` is when the `from` state began. `detail` is the exit status or HTTP status, when there is one. A response whose body broke off still has its status. No probe output is included, except that a `stdout` state is the output's first line.

To react to both directions, leave out `from` and `to`, choose a neutral type such as `vpn.changed`, and let each subscription select with `"match": {"to": "fail"}` or `"match": {"to": "ok"}`.

A confirmed change is saved before its event is recorded, and settled before the next reading. A crash in between neither loses nor repeats it. While the change or its event cannot be stored, the monitor runs no probe, tries to store it at each interval, and says why in `lastError`. Recording the event needs the same permission as running the probe, so it also waits while the node is leased, reserved or disabled, or while the fleet lock does not allow the monitor. An event is lost or repeated in two cases:

- Over the node's event rate limit, the event is lost, the state still advances, and `lastError` says so. That happens only if the monitor was allowed to record the event at that moment. Otherwise the change stays pending.
- If the node stops after it recorded the event and before it settled the change, and stays down until that event has left the log, the event is recorded a second time.

The node checks directly before it writes an event that the monitor has not expired and was not paused, replaced or removed. Those three commands wait for an event that is being written, so none appears after they have returned. Whoever takes over the ID of an expired monitor waits for it too. The exception is the same as [for a subscription](#pause-resume-and-remove): with a `note`, or `event_step_pending` from the node, one event of the earlier definition may still appear. The answers are the same too, with `event_monitor_not_found` for a monitor that was removed since. When the owner disables the machine, the node also ends the probes that run, and then records no event until the machine is enabled again. A change that it had observed by then stays pending. Only an event whose write hangs for more than five seconds can still appear. An event that was begun just before `expires` can become readable just after it. Its `time` is before `expires`.

A probe is a synchronous call on behalf of the monitor's creator. It leaves no task record. While it runs, `activities.list` shows it with kind `monitor`. It leaves no entry among the recent activities. What a monitor observed is saved at once, and its counters within five minutes. The first probe runs at a random point within the first interval. After a suspend the node probes once, not once per missed interval. Probes run often, so keep them cheap and read-only. They can use `envSecrets` and `headerSecrets`.

Probes give way to maintenance, to leases and to disabling the machine. They do not count as work that keeps a node busy. Once nothing else stands in the way of a managed update, a startup change or a new [lease](protocol.md#shared-pool-leases), it keeps new probes from starting, cancels those that run and waits at most five seconds for them to end. If one has not ended by then, the lease request or startup change fails and can be repeated, and the update releases its reservation and tries again by itself. A monitor that is recording its event counts as a running probe here, so a disk that hangs during that write has the same effect. The duration of a lease starts after the probes have ended. A cancelled probe, and every probe that is due while the node is leased, reserved or disabled, is an unknown reading.

Probes do not give way to tasks. A probe holds a normal slot until it ends, an execution slot for `exec.run` and an operation slot for `http.request`. With `maxTasks: 1`, a queued task can wait for the timeout of a probe that hangs, 30 seconds by default and at most 300. Give probes a short `timeoutSeconds`, and raise `maxTasks` on a node that has to start tasks promptly.

Pausing and removing a monitor follow the [same rules](#pause-resume-and-remove) as for a subscription, and both end the running probe. `monitor remove` returns when the removal of the definition is stored. What the monitor observed leaves its own file a moment later and is never used without the definition.

## Events on the orchestrator side

### MCP tools

| Tool | Use |
| --- | --- |
| `control_event_emit`, `control_event_read` | Record and read events on one machine |
| `control_event_share` | `action` `set`, `list` or `remove` for shares |
| `control_event_subscribe`, `control_event_subscriptions`, `control_event_unsubscribe` | Manage subscriptions and the shares that belong to them |
| `control_monitor_set`, `control_monitor_list`, `control_monitor_remove` | Manage monitors |

They take the same JSON objects as the CLI. To pause or resume, use `control_call` with `events.pause` or `monitors.pause` and `{"id":"ID","disabled":true}`. `control_guide` with topic `events` returns the instructions for AI agents. [Control Vault](vault.md) offers the same tools and commands, except `event follow` and `event emit` without `--node`.

### Let an AI host react

The regular `control mcp` server implements the [MCP Events extension](https://github.com/modelcontextprotocol/ext-events), `io.modelcontextprotocol/events`, for hosts that use MCP revision 2026-07-28 or later. It offers one event type, `control.event`, with two optional arguments: `node`, one machine by name or ID, and `type`, an exact type or `prefix.*`. Without `node` it covers the same machines as `control event follow`.

| Delivery | Use |
| --- | --- |
| Poll, `events/poll` | The host asks again with the cursor from the last answer. Suggested interval 10 seconds |
| Push, `events/stream` | The host keeps a request open and gets every event as a notification. At most 32 per session |
| Webhook, `events/subscribe` | Not implemented. The server answers `Unsupported` |

Push is offered only over stdio, which is what `control mcp` uses. Each occurrence has the `eventId` `SOURCE_ID:EPOCH:SEQ`, which never repeats, and a `cursor`. A host that stores the cursor can continue after a restart and gets `truncated: true` if events may be missing. The MCP server itself stores nothing. A push subscription ends with the session that opened it.

In an MCP host with event-triggered automations, the trigger names the server and the event. For OpenCode, the trigger would look like this if the server is configured as `control`. It follows the schema of OpenCode's automation tool and was not tried with a running automation:

```json
{ "type": "event", "server": "control", "event": "control.event", "args": { "node": "gatehouse", "type": "vpn.*" } }
```

The automation then runs its prompt or script on the orchestrator, with the orchestrator's login. It works only while that host runs. Use a subscription on a worker for anything that has to happen unattended. Use `control event follow --json` for scripts without an MCP host.

Event data reaches an AI agent like any other tool output from a remote machine. It is untrusted data. Write the automation's prompt so that the event decides when to look, not what to do.

## Authority and security

Creating a share, subscription or monitor needs the same authority as running work: an account client, an exact [instruction grant](delegation.md) or the node's local API, and permission for the method in the node's `allow` rules. Subscriptions and monitors also need permission for the capability they run. The node takes the owner from the authenticated connection, never from the request.

### Standing records outlive their creator

Shares, subscriptions and monitors are stored on the node. They are unlike instruction grants, which expire when idle and disappear on restart. These records have no idle expiry, survive restarts and updates, and work while every orchestrator is offline. **Revoking that key, or removing it, does not remove them.** Without a fleet lock they also keep working. Set `expires` on anything temporary.

There is no fleet-wide list. After a key was exposed, or to audit a fleet, look at every machine:

```sh
for node in $(control machines --compact | jq -r '.[].name'); do
    echo "== $node"
    control event shares "$node"
    control event subscriptions "$node"
    control monitor list "$node"
done
```

`owner` is the stable owner ID from `control session`, or the node's own ID for records created through its local API. Any permitted account client can remove a record, so the cleanup needs no access to the lost login.

The definitions are in `<dataDir>/events/`, unencrypted, and any permitted account client can list them with their arguments. Use secret references, never a literal credential in `env` or `headers`. A file that a node cannot read is moved aside with the suffix `.corrupt` and grants or runs nothing until you create the records again.

### The fleet lock

A share, subscription or monitor remembers the access key and owner of the account client that last wrote its definition, even if that repeated what was there. Pausing and resuming write no definition. Listings do not show the key. While a [fleet lock](console.md#lock-worker-access) is enforced, this key stands in for a caller:

- Creating a share needs one allowance that covers the source and every named reader. Creating a subscription needs one that covers the consumer and its named source.
- When a worker reads, the source asks the gateway for each share that covers the worker, whether the share's key has an allowance for both machines. The worker sees the types of the shares that pass. The source asks anew for every read, after it looked at its log, and again each time a waiting read looks. An event that was recorded after the access ended is therefore never returned.
- Before each action, the consumer needs a decision for the rule's key and both machines. Before each probe, a monitor needs one for its own machine. Only these two use an allowance again for ten seconds, and can [continue without an answer](#when-the-gateway-is-unreachable) for up to an hour.

A subscription across machines therefore keeps working under a lock if one allowance of the key that you used for `control event subscribe` covers both machines. Two allowances for one machine each are not enough. If no share passes, the reader gets `fleet_vault_denied`, whether or not a share names it. If the gateway gives no decision about one of the shares, the whole read is refused with `fleet_vault_unavailable` and tried again later.

Shares with workers made through a node's local API have no key and grant nothing while the fleet is locked. A share with the [web console](#show-events-in-the-web-console) needs no key, because it involves no second machine and only the owner's browser can use it. Subscriptions and monitors made that way act only on their own node and are exempt. Other records lack a key if the gateway did not support lock checks when they were last written, also if an earlier version had one. They work until the fleet is locked and then have to be written again. `lastError` of such a rule says so. An allowance for an earlier version of a rule does not count for a later one, with or without a key.

After you moved to another key, or the old one was revoked, the records still carry the old key. Log in with the new key on the same machine and OS account, so that you remain the owner, and repeat the definition. `control event subscribe` stores the new key in the rule and in its managed share, and reports the share as `rewritten`. `control event share` and `control monitor set` do the same for their records.

`control event read` and `follow` use the key of your own login. Through a node's local API they read other machines as that worker and need a share, as a subscription does. This also works under a lock, where a worker may not read the description of another machine. `follow` then lets the source decide about the read.

### What to rely on

- Event data is untrusted. A worker that may emit, or a compromised source, can send any content that fits the type rules. Let a command parse it as data, and never pass it to a shell or let it choose a file or host.
- A source can make an existing rule act as often as `cooldownSeconds` and `maxPerHour` allow. Set both for every action with a cost or side effect.
- Prefer named readers, exact types and a `match` to fleet-wide shares and `*`.
- Hints contain the log's epoch, the newest sequence number and up to four event types. The gateway passes them to the nodes of that fleet and to clients that follow events, whether or not a share covers them, and stores nothing. It never sees event data. Keep confidential names out of event types.

## Limits

| Limit | Value |
| --- | --- |
| Event data, type, ID | 16 KiB, 96 characters, 64 characters |
| Retained events per node | 4,096 events, 8 MiB and 90 days |
| Emitting, per node | Burst of 60, then 1 per second |
| Depth of a chain of events | 4 |
| One read | 256 events, default 64, and 1 MiB; 16 type patterns; a wait of 30 seconds; 64 waiting reads per node |
| Shares per node | 64, with 16 patterns and 64 readers each, and 1 MiB together |
| Subscriptions per node | 64, with 8 patterns and 8 `match` fields each |
| `match` names and string values | 1,024 bytes. Numbers within 2^53-1 whose decimal value survives a 64-bit float, as `0.1` does. Use a string for others |
| Action or probe arguments | 64 KiB, and 4 MiB for all subscriptions and 4 MiB for all monitors of a node |
| Sources read at the same time by a consumer | 4 |
| Sources remembered by a `*` subscription | 256 |
| Events remembered for each rule and source | 128 decisions, the event at which the rule waits and 16 others that wait |
| Monitors per node | 32, with 4 probes at the same time |
| One page for the web console | 50 events and 256 KiB; 2 reads at a time per machine, 16 per fleet and 64 per gateway |
| Machines in one `follow`, poll or push subscription | 256 |
| Push subscriptions per MCP session | 32 |
| Hints per node connection at the gateway | Burst of 20, then 2 per second; 512 bytes each |

These values are fixed and cannot be configured.

### Known limits

- [Restoring an older copy of a source's log](#replaced-and-restored-logs) is not supported.
- Counters, the cooldown and the hourly budget are [approximate after a crash](#when-the-consumer-reads) of the consumer.
- A node stores at most 32,768 waiting and decided events for all its rules together. Beyond that, the stored copy of some positions keeps only the event at which the rule waits. After a restart, the other waiting events there may not be counted.
- A monitor can record [a change twice](#monitor-something-periodically) if its node stays down for longer than events are retained.
- A running probe [holds an execution slot](#monitor-something-periodically), so a task can wait for it.
- The web console reads numbers in event data as 64-bit floats, so integers beyond 2^53 can look rounded there. `control event read` shows them exactly.
- A withdrawn allowance can take ten seconds to reach a node's own rules, and [up to an hour](#when-the-gateway-is-unreachable) if the node cannot reach its gateway.
- With an explicit `--api`, the client gets replies of other machines through the local node. If such a reply is malformed, the local node reports an ordinary error, not `event_reply_invalid`. `unsubscribe` then treats the source like one that is offline: it removes the rule and reports the share as left behind.
- [Control Vault](vault.md) does not pass on a node's refusal codes. Its broker reports every error of a node as `op_failed` with the node's message, and with outcome `unknown` unless nothing was sent. `subscribe` and `unsubscribe` then stop without cleaning up, and cannot tell a conflict or refusal from a lost reply. `event_step_pending` and `event_superseded` both arrive as such an error, so there is no `note`, and only the message tells whether the change still holds.
- Taking over the ID of an expired record waits for what that had begun and then decides again. If other changes of the record keep coming, it can go on trying until they stop or its request ends.
- A removed rule or monitor whose removal is not stored yet is [listed](#pause-resume-and-remove) with `expires` equal to `created`. If the node's clock was set back, a replacement by the same owner could in theory have the same value.

## Refusals

A refusal has an RPC `code`. Its `outcome` is `not_accepted`, which means that nothing was stored, unless the table says otherwise. `control event subscribe` and `unsubscribe` consist of several requests. They report `unknown` if anything that they did remains, whatever the code of the request that failed, and always with `event_reply_invalid`.

| Code | Meaning |
| --- | --- |
| `event_invalid` | A malformed request or definition |
| `event_not_authorized` | The caller has no authority for the method, or for the capability that a rule would run |
| `event_not_admitted` | The node accepts no work now, for example because it is disabled or being updated |
| `event_capability_unknown` | The node has no such capability |
| `event_storage_failed` | A write failed. With outcome `unknown`, the message says what is known. An event may have been stored. It names two things separately: what is stored, and whether the change is in effect. A new definition that is only possibly stored is not in effect, but a restart may put it into effect. A pause or removal is in effect, but a restart may undo it. That is also the answer if its request ended or the node stopped before it could be stored. Read the current record before you repeat anything, and repeat a pause or removal only if that is still the record to change. Read the log before you repeat an `emit`. If the change does not hold any more, the code is `event_superseded` or one for a missing record instead |
| `event_step_pending` | Outcome `unknown`. The change was in effect when the node answered, but a task or event that an earlier definition with this ID had begun was not finished, and may still appear once. Do not repeat the change. The event and monitor commands and tools report success with a `note` instead, `subscribe` and `monitor set` only after they read the record back. With `control call` you see the code. If storing failed as well, the code is `event_storage_failed` |
| `event_superseded` | Outcome `unknown`. The change took effect, but did not hold any more when the node answered, because somebody else [changed the record](#pause-resume-and-remove) since. The message says what it is now, and whether something of an earlier definition may still appear. Read the record before you do anything else |
| `event_rate_limited` | The node's limit for new events is used up |
| `event_loop` | The event is more than 4 events into a chain |
| `event_conflict` | The event ID belongs to a retained event with another type or data |
| `events_not_shared` | No live share covers the reading worker, and no fleet lock is enforced |
| `event_share_conflict`, `event_subscription_changed` | The share or subscription is not in the state that `ifRevision` requires. `subscribe` also uses the second code, with outcome `unknown`, if its rule took effect with `event_step_pending` and was changed again before it could be read back |
| `event_reply_invalid` | From the client, not a node, with outcome `unknown`. A node's reply cannot be read, is too large, or does not confirm what was stored or removed. Nothing was changed after it. It can also be a list that was read before any change. See [managed shares](#managed-shares) |
| `event_share_owned`, `event_subscription_owned`, `event_monitor_owned` | The record belongs to another owner, who alone can replace or resume it |
| `event_share_limit`, `event_subscription_limit`, `event_monitor_limit` | The node has too many of these records, or they are too large together |
| `event_subscription_conflict` | Another subscription ID differs only by letter case |
| `event_subscription_not_found`, `event_monitor_not_found` | There is nothing to pause or resume. Removing an absent record is not an error. With outcome `unknown`, your change of the record took effect, and the record was removed before the node answered. That includes a pause. The message says whether a task or event of an earlier definition may still appear |
| `node_closing` | The node is shutting down |
| `fleet_vault_denied`, `fleet_vault_unavailable` | The fleet lock refuses the request or allows no share, or the gateway gave no decision |
| `cancelled`, `deadline_exceeded` | The request ended before the node changed anything |

## Compatibility and upgrades

Upgrade the gateway first, then the nodes, then the CLI and the MCP server. Events need no configuration and no enrollment change.

| Combination | Behaviour |
| --- | --- |
| Older gateway | It does not advertise `eventHints`, and nodes send it none. A subscription to a named source still works, with delays of up to about five minutes. A subscription to `*` does nothing. `follow` and push wait at each source instead of for hints |
| Older node as source or consumer | `node.describe` has no `events` entry. Commands that need it fail before they change anything. `follow` counts the machine as without event support |
| Source without `now` in its answers | The consumer uses its own clock for an event's age. Keep the clocks of both machines synchronized until the source is upgraded |
| Node that reports no `revision` for shares or subscriptions, or the same one again | The client changes no existing subscription there, or stops after the first write, with `event_reply_invalid`, and asks you to upgrade the node |
| Gateway or node without console events | The console shows no notifications of these machines. A node that predates `console` refuses such a share, and stores nothing |
| Older client | It has no event commands. The nodes' rules run regardless |

Nodes and followers negotiate hints on every connection to the gateway, so they use them as soon as they reconnect to an upgraded one. An older node version ignores `<dataDir>/events/`. After a downgrade its rules pause, and they continue after the next upgrade.

This table describes the code and its tests. Old releases were not run against the new ones.

See [protocol reference](protocol.md#events) for wire formats and [design decisions](decisions.md#d210-events-as-data-pulled-by-their-consumers) for the reasons behind them.
