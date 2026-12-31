# TailRemote setup

Install [TailRemote](https://github.com/LewisOrton/tailremote) on the worker with its owner's approval. Merge [node-config.json](node-config.json) into that worker's profile, keep the other settings, and replace the placeholder with the absolute path of the native executable. Then restart the node while it is idle.

```sh
control screen host worker
control screen view worker
```

Open the printed URL in a browser on the same computer. Ctrl+C closes the view, but the worker keeps sharing its screen. To end that:

```sh
control screen run worker -- stop
control screen run worker -- direct off
```

See [live screen](../../docs/screen.md) for paths, security and limits.
