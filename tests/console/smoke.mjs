// Optional browser verification. All state, credentials, and processes belong to
// this fixture. No saved Control login, real fleet, or desktop profile is used.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createHash, webcrypto } from "node:crypto";
import { mkdtemp, writeFile, mkdir, readFile } from "node:fs/promises";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";

const root = fileURLToPath(new URL("../..", import.meta.url));
const binary =
  process.env.CONTROL_CONSOLE_TEST_BINARY ||
  path.join(
    root,
    "bin",
    process.platform === "win32" ? "control.exe" : "control",
  );
const dir = await mkdtemp(path.join(tmpdir(), "control-console-smoke-"));
const superkey = "isolated-console-test-superuser-credential";
const password = "isolated browser password";
const processes = [];
const logs = [];
let browser;

async function freePort() {
  const server = createServer();
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const port = server.address().port;
  await new Promise((resolve) => server.close(resolve));
  return port;
}
function start(args, env = {}) {
  const child = spawn(binary, args, {
    cwd: dir,
    env: {
      ...process.env,
      CONTROL_TOKEN: "",
      CONTROL_USER_KEY: "",
      CONTROL_SUPERUSER_KEY: "",
      CONTROL_HOME: path.join(dir, "home"),
      CONTROL_CONFIG: path.join(dir, "unused.json"),
      CONTROL_RELEASE_TOKEN: "",
      CONTROL_RELEASE_REPO: "",
      ...env,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const exited = new Promise((resolve) => {
    child.once("exit", resolve);
    child.once("error", (error) => {
      logs.push(error.message);
      resolve();
    });
  });
  processes.push({ child, exited });
  child.stdout.on("data", (data) => logs.push(data.toString()));
  child.stderr.on("data", (data) => logs.push(data.toString()));
}
async function until(check, message) {
  const deadline = Date.now() + 30000;
  while (Date.now() < deadline) {
    if (await check()) return;
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error(message);
}

async function assertGatewayProxySetup(page) {
  let setup = {
    supported: true, enabled: false,
    interfaces: [
      { name: "Ethernet <test>", address: "192.168.10.5", prefix: "192.168.10.0/24" },
      { name: "VPN", address: "fd00::5", prefix: "fd00::/64" },
    ],
    dependents: { invitations: 0, children: 0, retiring: 0, machines: 0 },
  };
  const writes = [];
  let loseReply = false;
  const endpoint = "**/console/api/fleet/nodes/*/proxy";
  await page.route(endpoint, async (route) => {
    const request = route.request();
    if (request.method() === "PUT") {
      const value = request.postDataJSON();
      writes.push(value);
      setup = { ...setup, enabled: value.enabled, settings: value.enabled ? value : setup.settings };
      if (loseReply) {
        loseReply = false;
        await route.abort("failed");
        return;
      }
    }
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(setup) });
  });
  const open = async () => {
    await page.getByRole("button", { name: "Actions for browser-worker", exact: true }).click();
    await page.locator('#machine-menu [data-action="worker-proxy"]').click();
    await page.locator('#modal-form input[name="enabled"]').waitFor();
  };
  try {
    await open();
    assert.equal(writes.length, 0, "Opening proxy settings must not enable a listener");
    assert.equal(await page.locator('#modal-form input[name="enabled"]').isChecked(), false);
    assert.ok(await page.locator("#proxy-settings-fields").isHidden());
    await page.locator('#modal-form input[name="enabled"]').check();
    await page.locator('#modal-form select[name="interfaceAddress"]').selectOption("0");
    assert.equal(await page.locator('#modal-form textarea[name="sources"]').inputValue(), "192.168.10.0/24");
    assert.equal(await page.locator("#modal-form img").count(), 0, "Interface labels must not become markup");
    await page.locator('#modal-form input[name="port"]').fill("4321");
    await page.locator('#modal-form textarea[name="sources"]').fill("192.168.10.20\n192.168.10.32/28");
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(writes, [{
      enabled: true, interface: "Ethernet <test>", address: "192.168.10.5",
      port: 4321, sources: ["192.168.10.20/32", "192.168.10.32/28"],
    }], "Enabling must submit the exact chosen interface, address and sources");

    setup.dependents.children = 2;
    setup.dependents.machines = 1;
    setup.dependents.retiring = 1;
    await open();
    assert.ok(await page.locator('#modal-form input[name="enabled"]').isDisabled());
    assert.ok(await page.locator("#modal-form button[type=submit]").isDisabled());
    await page.getByText("Move or remove these dependencies", { exact: false }).waitFor();
    await page.getByText("In use by 1 machine.", { exact: false }).waitFor();
    await page.getByText("1 removed context has not yet acknowledged removal.", { exact: false }).waitFor();
    assert.ok((await page.locator("#modal-form").textContent()).includes("control machines proxies release CHILD_ID"));
    assert.ok(!(await page.locator("#modal-form").textContent()).includes("retiring"));
    await page.locator('#modal-form [data-action="close"]').click();
    assert.equal(writes.length, 1, "A dependent child must block disabling or reconfiguring the proxy");

    setup.dependents.children = 0;
    setup.dependents.machines = 0;
    setup.dependents.retiring = 0;
    await open();
    assert.ok(await page.locator('#modal-form input[name="enabled"]').isChecked(), "Zero dependents must not disable the explicit setting");
    await page.locator('#modal-form input[name="enabled"]').uncheck();
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(writes.at(-1), { enabled: false }, "Disabling must be an explicit mutation");

    setup.enabled = true;
    await open();
    await page.locator('#modal-form input[name="enabled"]').uncheck();
    loseReply = true;
    await page.locator("#modal-form button[type=submit]").click();
    await until(async () => (await page.locator("#modal-form .form-error").textContent()).length > 0, "Uncertain proxy write was not reported");
    const attempted = writes.length;
    await page.locator("#modal-form button[type=submit]").click();
    await page.getByText("Reload settings to check whether the previous change", { exact: false }).waitFor();
    assert.equal(writes.length, attempted, "An uncertain proxy write must not be replayed");
    await page.getByRole("button", { name: "Reload settings", exact: true }).click();
    await until(async () => !(await page.locator('#modal-form input[name="enabled"]').isChecked()), "Reload did not inspect the applied setting");
    await page.locator('#modal-form [data-action="close"]').click();

    setup.supported = false;
    await page.getByRole("button", { name: "Actions for browser-worker", exact: true }).click();
    await page.locator('#machine-menu [data-action="worker-proxy"]').click();
    await page.getByText("This machine does not allow gateway proxy management", { exact: false }).waitFor();
    assert.equal(await page.locator('#modal-form input[name="enabled"]').count(), 0);
    await page.getByRole("button", { name: "Close", exact: true }).click();

    let releaseRead, completeRead;
    const gate = new Promise((resolve) => { releaseRead = resolve; }),
      completed = new Promise((resolve) => { completeRead = resolve; });
    await page.route(endpoint, async (route) => {
      await gate;
      await route.fulfill({ json: { ...setup, supported: true } });
      completeRead();
    });
    try {
      await page.getByRole("button", { name: "Actions for browser-worker", exact: true }).click();
      await page.locator('#machine-menu [data-action="worker-proxy"]').click();
      await page.locator("#proxy-settings-loading").waitFor();
      await page.keyboard.press("Escape");
      releaseRead();
      await completed;
      await page.evaluate(() => new Promise(requestAnimationFrame));
      assert.equal(await page.locator("#dialog").isVisible(), false, "A cancelled settings read must not reopen the dialog");
    } finally {
      releaseRead();
    }
  } finally {
    await page.unroute(endpoint);
  }
}
// Runs one CLI command of the fixture to its end.
async function cli(args) {
  const child = spawn(binary, args, {
    cwd: dir,
    env: { ...process.env, CONTROL_TOKEN: "", CONTROL_USER_KEY: "", CONTROL_SUPERUSER_KEY: "", CONTROL_HOME: path.join(dir, "home"), CONTROL_CONFIG: path.join(dir, "unused.json") },
    stdio: ["ignore", "pipe", "pipe"],
  });
  let output = "";
  child.stdout.on("data", (data) => (output += data));
  child.stderr.on("data", (data) => (output += data));
  const code = await new Promise((resolve) => child.once("close", resolve));
  assert.equal(code, 0, `control ${args.join(" ")}: ${output}`);
  return output;
}
const readStates = (page) => page.evaluate(() => JSON.stringify(localStorage));
// waitForFunction treats a pending import promise as a truthy result. Poll the
// resolved value instead, including in background tabs without animation frames.
const waitForModule = (page, check, arg) =>
  until(() => page.evaluate(check, arg), `Console did not settle: ${check.name || check}`);
// Playwright evaluates these functions in the document. Import the same module
// instances as the page, including live bindings that change on sign-out.
const idle = async () => !(await import("/console/static/state.js")).state.busy;
const refreshConsole = async (manual = false) => (await import("/console/static/console.js")).refresh(manual);
const logoutConsole = async () => {
  const { api } = await import("/console/static/api.js");
  const { showLogin } = await import("/console/static/console.js");
  await api("logout", "POST");
  showLogin();
};
const noticesSettled = async () => {
  const { noticeReads, noticeQueue } = await import("/console/static/events.js");
  return noticeReads === 0 && noticeQueue.size === 0;
};
// Rendering replaces rows. Check the focused element in one step, because a
// locator can find a row that is replaced before its evaluation runs.
const focusMatches = (page, selector) => page.evaluate((selector) => !!document.activeElement?.matches(selector), selector);
const desktopEnabled = async () => (await import("/console/static/events.js")).desktopNotices();
const unreadCount = (page) => page.locator("#bell-count").evaluate((badge) => (badge.hidden ? "" : badge.textContent));
async function untilUnread(page, count) {
  await until(async () => {
    await refreshPage(page);
    return (await unreadCount(page)) === count;
  }, `The bell did not show ${count || "nothing"} unread`);
}

// The real path: a worker shares events, the gateway relays what it cannot
// read, and Web Crypto opens what Go sealed.
async function assertNotificationsFromWorker(browser, config) {
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, colorScheme: "dark", reducedMotion: "reduce" });
  const page = await context.newPage(),
    errors = [],
    bodies = [];
  page.on("pageerror", (error) => errors.push(error.message));
  page.on("response", async (response) => {
    if (/\/nodes\/[^/]+\/events\?/.test(response.url())) bodies.push(response.url() + (await response.text().catch(() => "")));
  });
  const emit = (type, data) => cli(["--config", config, "event", "emit", type, JSON.stringify(data)]);
  const local = ["--config", config, "--api", "http://127.0.0.1:" + nodePort, "event"];
  const title = 'Backup failed <img src=x onerror="alert(1)"> private-title';
  try {
    await emit("notice.before", { title: "Recorded before the share" });
    await login(page, "browser-owner");
    await pageLink(page, "events");
    await page.getByText("Choose which events a machine shows here.", { exact: true }).waitFor();
    assert.match(await page.locator(".notice-setup").innerText(), /control event share browser-worker .*"console":true/);
    assert.equal(bodies.length, 0, "Without a share nothing is read");
    await cli([...local, "share", "", '{"id":"console","types":["notice.*","vpn.*"],"console":true}']);
    await until(async () => {
      await refreshPage(page);
      return (await page.locator(".notice-item").count()) === 1;
    }, "A new share did not show the history it covers");
    assert.equal(await unreadCount(page), "", "An event from before the first visit is history");
    await page.locator('.brand[href="#overview"]').click();

    await emit("other.event", { title: "Not shared" });
    await emit("notice.backup", { title, message: "Line one\nline two \u202egnp.exe", level: "error", database: "orders", exit: 28, nested: { a: 1 }, ok: false });
    await untilUnread(page, "1");
    const toast = page.locator("#toast");
    await toast.filter({ hasText: "private-title on browser-worker" }).waitFor();
    assert.equal(await page.locator("#toast img, #bell-menu img").count(), 0, "Event text must not become markup");
    await page.locator("#bell").click();
    const row = page.locator("#bell-list .bell-notice").first();
    assert.equal(await row.locator(".notice-title").textContent(), title);
    assert.equal(await row.locator(".notice-message").textContent(), "Line one line two gnp.exe", "Formatting characters must not reorder text");
    assert.equal(await page.locator("#bell").getAttribute("aria-label"), "Notifications, 1 unread");
    // Opening a notice leads to it and leaves it unread until the page is left.
    await row.click();
    const open = page.locator(".notice-item.open");
    await open.waitFor();
    assert.equal(await page.locator("#page-title").textContent(), "Events");
    assert.equal(await focusMatches(page, ".notice-item.open .notice-row"), true);
    assert.equal(await unreadCount(page), "1");
    assert.deepEqual(await page.locator(".notice-head").innerText().then((text) => text.split(/\s+/)), ["Notification", "Machine", "Type", "Time"]);
    const json = JSON.parse(await open.locator("pre").textContent());
    assert.equal(json.title, title);
    assert.deepEqual([json.database, json.exit, json.ok, json.nested], ["orders", 28, false, { a: 1 }]);
    assert.match(await open.locator("pre").textContent(), /\\u202egnp/, "JSON must show invisible characters");
    await open.getByRole("button", { name: "Copy JSON", exact: true }).focus();
    await refreshPage(page);
    // The refresh starts an event read that renders once more when it ends.
    await waitForModule(page, noticesSettled);
    assert.equal(await open.locator("pre").count(), 1, "Polling must keep open details");
    assert.equal(await focusMatches(page, '.notice-item.open [data-action="event-copy"]'), true, "Polling must keep focus");
    assert.equal(await page.locator(".notice-item").count(), 2);
    assert.equal(await page.getByText("Not shared").count(), 0);
    if (process.env.CONTROL_CONSOLE_SCREENSHOTS) {
      await mkdir(process.env.CONTROL_CONSOLE_SCREENSHOTS, { recursive: true });
      await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, "notifications-detail.png") });
    }
    assert.equal(await page.locator("img").count(), 0);
    await page.locator('.brand[href="#overview"]').click();
    await untilUnread(page, "");
    await page.reload();
    await page.locator(".machine-table").waitFor();
    await refreshPage(page);
    await untilUnread(page, "");

    assert.ok(bodies.length >= 3);
    assert.ok(!bodies.some((body) => /private-title|notice\.|orders/.test(body)), "The gateway must only relay sealed events");
    assert.match(await readStates(page), /control-event-read:user:/);
    assert.doesNotMatch(await readStates(page), /private-title|notice\.|orders/, "Browser storage must hold no event content");

    // Withdrawing the share ends access to what was loaded.
    await pageLink(page, "events");
    await page.locator(".notice-item").first().waitFor();
    await cli([...local, "unshare", "", "console"]);
    await until(async () => {
      await refreshPage(page);
      return (await page.locator(".notice-item").count()) === 0;
    }, "Notifications outlived their share");
    await page.getByText("Choose which events a machine shows here.", { exact: true }).waitFor();
    assert.deepEqual(errors, []);
  } finally {
    await context.close();
  }
}

// Seals fixture pages like a worker does.
async function sealEvents(node, query, page) {
  const { subtle } = webcrypto,
    text = new TextEncoder(),
    protocol = "control-console-events-v1",
    pair = await subtle.generateKey({ name: "ECDH", namedCurve: "P-256" }, false, ["deriveBits"]),
    browserKey = await subtle.importKey("raw", Buffer.from(query.get("key"), "base64url"), { name: "ECDH", namedCurve: "P-256" }, false, []),
    material = await subtle.importKey("raw", await subtle.deriveBits({ name: "ECDH", public: browserKey }, pair.privateKey, 256), "HKDF", false, ["deriveKey"]),
    key = await subtle.deriveKey({ name: "HKDF", hash: "SHA-256", salt: new Uint8Array(), info: text.encode(protocol + "\0" + node) }, material, { name: "AES-GCM", length: 256 }, false, ["encrypt"]),
    nonce = webcrypto.getRandomValues(new Uint8Array(12)),
    additionalData = text.encode([protocol, node, query.get("id"), query.get("before") || "", query.get("limit")].join("\0")),
    ciphertext = await subtle.encrypt({ name: "AES-GCM", iv: nonce, additionalData }, key, text.encode(JSON.stringify(page)));
  const encode = (data) => Buffer.from(data).toString("base64");
  return { key: encode(await subtle.exportKey("raw", pair.publicKey)), nonce: encode(nonce), ciphertext: encode(ciphertext) };
}

// Two machines with event logs, for a page or for all pages of a context.
async function mockNoticeFleet(target) {
  const machine = (name, digit, skew = 0) => ({ id: digit.repeat(64), name, skew, online: true, shared: true, epoch: "epoch-1", base: 0, events: [], failure: null, gate: null, reads: 0 });
  const alpha = machine("alpha", "a"),
    beta = machine("beta", "b", 3 * 3600 * 1000),
    fleet = [alpha, beta];
  const add = (m, ago, type, data, origin = "api") => {
    const seq = (m.events[0]?.seq || m.base) + 1;
    m.events.unshift({ seq, id: m.name + "-" + seq, type, origin, time: new Date(Date.now() - ago + m.skew).toISOString(), ...(data ? { data } : {}) });
  };
  let snapshot;
  await target.route("**/console/api/status", async (route) => {
    snapshot ??= await (await route.fetch()).json();
    await route.fulfill({ json: { ...snapshot, observedAt: new Date().toISOString(), nodes: fleet.map((m) => ({
      ...snapshot.nodes[0], id: m.id, name: m.name, online: m.online, status: m.online ? "summary" : "offline", disabled: false, controlPending: false, labels: {},
      consoleEvents: m.online && m.shared ? { epoch: m.epoch, seq: m.events[0]?.seq || 0 } : undefined,
    })) } });
  });
  await target.route(/\/console\/api\/fleet\/nodes\/[^/]+\/events\?/, async (route) => {
    const url = new URL(route.request().url()),
      m = fleet.find((entry) => entry.id === url.pathname.split("/").at(-2)),
      query = url.searchParams,
      [epoch, seq] = (query.get("before") || "").split(":"),
      candidates = m.events.filter((e) => e.seq > m.base && (epoch !== m.epoch || e.seq < Number(seq))),
      events = candidates.slice(0, Number(query.get("limit")));
    m.reads++;
    await m.gate;
    if (m.failure?.status) return route.fulfill({ status: m.failure.status, body: m.failure.body });
    const result = { events, epoch: m.epoch, head: m.events[0]?.seq || 0, base: m.base, now: new Date(Date.now() + m.skew).toISOString(),
      ...(candidates.length > events.length ? { older: m.epoch + ":" + events.at(-1).seq } : {}), ...(m.failure?.page || {}) };
    return route.fulfill({ json: await sealEvents(m.failure?.node || m.id, query, result) });
  });
  return { alpha, beta, add };
}

// Several machines with logs of their own: paging, gaps, clocks, offline
// machines, replaced logs and answers that cannot be used.
async function assertNotificationFixtures(browser) {
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, colorScheme: "dark", reducedMotion: "reduce" });
  const page = await context.newPage(),
    errors = [],
    minute = 60000;
  page.on("pageerror", (error) => errors.push(error.message));
  const { alpha, beta, add } = await mockNoticeFleet(page);
  const titles = () => page.locator(".notice-item .notice-title").allTextContents();
  const settled = async () => {
    await refreshPage(page);
    await waitForModule(page, noticesSettled);
  };
  try {
    for (let i = 60; i > 0; i--) add(alpha, i * 10 * minute, "notice.a", { title: "alpha " + i });
    for (let i = 5; i > 0; i--) add(beta, i * 60 * minute + minute, "notice.b", { title: "beta " + i });
    await login(page, "browser-owner");
    await pageLink(page, "events");
    await page.locator(".notice-item").first().waitFor();
    await settled();
    assert.equal(await unreadCount(page), "", "History from before the first visit is not unread");
    let list = await titles();
    assert.deepEqual(list.slice(0, 8), ["alpha 1", "alpha 2", "alpha 3", "alpha 4", "alpha 5", "alpha 6", "beta 1", "alpha 7"], "Times are compared by each machine's own clock");
    assert.equal(list.length, 55);
    assert.equal(list.at(-1), "alpha 50", "Nothing older is listed before its machine was read back that far");
    await page.getByRole("button", { name: "Load older", exact: true }).click();
    await page.getByText("alpha 60", { exact: true }).waitFor();
    assert.equal((await titles()).length, 65);
    assert.equal(await page.getByRole("button", { name: "Load older", exact: true }).count(), 0);
    const reads = alpha.reads;
    await page.evaluate(refreshConsole);
    await waitForModule(page, idle);
    assert.equal(alpha.reads, reads, "An unchanged position must not be read again");

    // More new events than one page leave no hidden gap.
    await page.locator('.brand[href="#overview"]').click();
    for (let i = 1; i <= 70; i++) add(alpha, 0, "notice.a", { title: "burst " + i });
    await settled();
    assert.equal(await unreadCount(page), "50+");
    await page.locator("#bell").click();
    assert.equal(await page.locator("#bell-list .bell-notice").count(), 5);
    await page.keyboard.press("Escape");
    await page.locator("#bell-menu").waitFor({ state: "hidden" });
    await settled();
    assert.equal(await unreadCount(page), "50+", "Showing five of many must not mark the rest read");
    await pageLink(page, "events");
    await page.getByRole("button", { name: "Load older", exact: true }).click();
    await page.getByText("burst 1", { exact: true }).waitFor();
    list = await titles();
    assert.deepEqual(list.filter((title) => title.startsWith("burst")), Array.from({ length: 70 }, (_, i) => "burst " + (70 - i)));
    assert.equal(await unreadCount(page), "70");
    await page.locator('.brand[href="#overview"]').click();
    await untilUnread(page, "");

    // Monitors, levels and filters.
    const since = new Date(Date.now() + beta.skew - 95 * minute).toISOString();
    add(beta, 0, "vpn.changed", { monitor: "vpn", title: "Office VPN", from: "ok", to: "fail", since, detail: 1 }, "monitor:vpn");
    add(alpha, 0, "notice.a", { title: "Disk failed", level: "error" });
    add(alpha, 0, "notice.a", { title: "", from: "ok", to: "fail" });
    await settled();
    await page.locator("#toast").filter({ hasText: "2 new alerts from alpha and beta" }).waitFor();
    await page.locator("#toast button").click();
    await page.locator(".notice-item").first().waitFor();
    assert.equal(await page.locator("#toast").isHidden(), true);
    const vpn = page.locator(".notice-item").filter({ hasText: "Office VPN" });
    assert.equal(await vpn.locator(".notice-message").textContent(), "ok → fail");
    assert.equal(await vpn.locator(".notice-icon.warning").count(), 1);
    await vpn.locator(".notice-row").click();
    assert.deepEqual(JSON.parse(await vpn.locator("pre").textContent()), { monitor: "vpn", title: "Office VPN", from: "ok", to: "fail", since, detail: 1 });
    const plain = page.locator(".notice-item").filter({ has: page.locator(".notice-title", { hasText: /^notice\.a$/ }) });
    assert.equal(await plain.locator(".notice-icon.info").count(), 1, "Only a monitor reports a change of state");
    assert.equal(await plain.locator(".notice-message").count(), 0);
    await page.getByRole("button", { name: /^Errors/ }).click();
    assert.deepEqual(await titles(), ["Disk failed"]);
    await page.locator("#events-machine").selectOption(beta.id);
    await page.getByText("No matching notifications", { exact: true }).waitFor();
    await page.getByRole("button", { name: "Clear filters", exact: true }).click();
    assert.equal(await page.locator("#events-machine").inputValue(), "");
    await page.locator("#events-type").selectOption("vpn.changed");
    assert.deepEqual(await titles(), ["Office VPN"]);
    await settled();
    assert.equal(await page.locator("#events-type").inputValue(), "vpn.changed", "Polling must keep filters");
    await page.locator("#events-type").selectOption("");

    // An offline machine keeps what was loaded and is marked on its rows only.
    beta.online = false;
    await settled();
    await vpn.locator('.notice-machine.offline[title="Offline"]').waitFor();
    assert.equal(await vpn.locator(".notice-machine").evaluate((element) => element.offsetHeight), await page.locator(".notice-machine:not(.offline)").first().evaluate((element) => element.offsetHeight), "Offline must not add a line");
    assert.equal(await page.locator(".notice-remark").count(), 0, "Offline is shown on the rows, not as a remark");
    await page.locator('.brand[href="#overview"]').click();
    add(beta, 0, "notice.b", { title: "Recorded while disconnected" });
    beta.online = true;
    await untilUnread(page, "1");

    // A replaced log starts over by time, and says that something may be gone.
    Object.assign(beta, { epoch: "epoch-2", events: [], base: 0 });
    add(beta, 20 * minute, "notice.b", { title: "Copied from before" });
    add(beta, 0, "notice.b", { title: "First of the new log" });
    await until(async () => {
      await settled();
      return beta.reads > 0 && await page.evaluate(async (id) => {
        const { noticeSources } = await import("/console/static/events.js");
        return noticeSources.size === 2 && noticeSources.get(id).epoch === "epoch-2";
      }, beta.id);
    }, "A replaced log was not read");
    assert.equal(await unreadCount(page), "1");
    await pageLink(page, "events");
    await page.locator(".notice-remark").filter({ hasText: "Some older notifications from beta may be missing" }).waitFor();
    await page.getByRole("button", { name: "Mark all read", exact: true }).click();
    assert.equal(await unreadCount(page), "");
    assert.equal(await page.locator(".notice-remark").count(), 0);

    // Answers that cannot be used change nothing and are retried more slowly.
    const before = await titles();
    for (const failure of [
      { status: 504, body: "the machine did not answer" },
      { node: "c".repeat(64) },
      { page: { events: [{ seq: 1, id: {}, type: [], time: "x", origin: null }] } },
      { page: { events: "none" } },
    ]) {
      alpha.failure = failure;
      add(alpha, 0, "notice.a", { title: "Behind a failure" });
      await settled();
      await page.locator(".notice-remark").filter({ hasText: "Could not read alpha" }).waitFor();
      assert.deepEqual(await titles(), before);
      const failed = alpha.reads;
      await page.evaluate(refreshConsole);
      await waitForModule(page, idle);
      assert.equal(alpha.reads, failed, "A failed read must wait before the next try");
    }
    alpha.failure = null;
    await settled();
    assert.equal(await page.getByText("Behind a failure", { exact: true }).count(), 4);

    // A snapshot that arrives during a read queues the machine again. If that
    // read then fails, the queued one has to wait as well.
    let answer;
    alpha.gate = new Promise((resolve) => { answer = resolve; });
    alpha.failure = { status: 504, body: "the machine did not answer" };
    add(alpha, 0, "notice.a", { title: "Behind a slow failure" });
    const slow = alpha.reads;
    await page.evaluate(refreshConsole);
    await until(() => alpha.reads === slow + 1, "The slow read did not start");
    await waitForModule(page, idle);
    await page.evaluate(refreshConsole);
    await waitForModule(page, idle);
    answer();
    await waitForModule(page, noticesSettled);
    assert.equal(alpha.reads, slow + 1, "A queued read must respect the pause after a failure");
    alpha.gate = alpha.failure = null;
    await settled();
    await page.getByText("Behind a slow failure", { exact: true }).waitFor();

    // The loaded-and-unread count used to overflow by 2px at 768px.
    // Keep the full width even while the event list scrolls.
    assert.match(await page.locator(".notice-tools .result-count").textContent(), /^\d+ loaded · \d+\+? unread$/);
    for (const width of [1280, 1024, 900, 820, 800, 780, 768, 761, 760, 700, 651, 650, 600, 390, 320]) {
      await page.setViewportSize({ width, height: 844 });
      const fit = await page.evaluate(() => {
        const scroll = /** @type {HTMLElement} */ (document.querySelector(".content-scroll")),
          tools = /** @type {HTMLElement} */ (document.querySelector(".notice-tools")),
          count = /** @type {HTMLElement} */ (document.querySelector(".notice-tools .result-count")),
          edge = tools.getBoundingClientRect().right - parseFloat(getComputedStyle(tools).paddingRight);
        return { vertical: scroll.scrollHeight > scroll.clientHeight, gutter: scroll.offsetWidth - scroll.clientWidth, scroll: scroll.scrollWidth - scroll.clientWidth, tools: tools.scrollWidth - tools.clientWidth, count: count.getBoundingClientRect().right - edge, clipped: count.scrollWidth - count.clientWidth };
      });
      assert.ok(fit.vertical, `The check needs a scrolling list at ${width}px`);
      assert.equal(fit.gutter, 0, `The scrollbar took space at ${width}px`);
      assert.deepEqual([fit.scroll <= 0, fit.tools <= 0, fit.count <= 0.5, fit.clipped <= 0], [true, true, true, true], `The notification toolbar overflows at ${width}px: ${JSON.stringify(fit)}`);
    }

    for (const width of [1280, 768, 390, 320]) {
      await page.setViewportSize({ width, height: 844 });
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth && document.querySelector("#app").scrollWidth <= innerWidth &&
        document.querySelector(".content-scroll").scrollWidth <= document.querySelector(".content-scroll").clientWidth), `Notifications overflow at ${width}px`);
      await page.locator("#bell").click();
      const box = await page.locator("#bell-menu").boundingBox();
      assert.ok(box && box.x >= 0 && box.x + box.width <= width && box.y + box.height <= 844, `The bell's menu leaves the viewport at ${width}px`);
      if (process.env.CONTROL_CONSOLE_SCREENSHOTS) {
        await mkdir(process.env.CONTROL_CONSOLE_SCREENSHOTS, { recursive: true });
        await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, `notifications-bell-${width}.png`) });
      }
      await page.keyboard.press("Escape");
      if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
        await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, `notifications-${width}.png`) });
    }
    await page.setViewportSize({ width: 1280, height: 900 });

    // Signing out forgets every notice and keeps only read positions.
    await page.evaluate(logoutConsole);
    assert.deepEqual(await page.evaluate(async () => {
      const { noticeSources, pendingAlerts } = await import("/console/static/events.js");
      return [noticeSources.size, document.querySelector("#bell-list").textContent.includes("alpha"), pendingAlerts.size];
    }), [0, false, 0]);
    assert.doesNotMatch(await readStates(page), /Office VPN|burst|notice\./);
    assert.deepEqual(errors, []);
  } finally {
    await context.close();
  }
}
// Clearing and retention hide notifications in this browser. Nothing is sent to
// a machine, and what arrives later is listed again.
async function assertClearedNotifications(browser) {
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, colorScheme: "light", reducedMotion: "reduce" }),
    page = await context.newPage(),
    errors = [],
    day = 86400000;
  page.on("pageerror", (error) => errors.push(error.message));
  const { alpha, beta, add } = await mockNoticeFleet(context);
  const writes = [];
  page.on("request", (request) => { if (request.method() !== "GET" && !request.url().endsWith("/login")) writes.push(request.url()); });
  const titles = () => page.locator(".notice-item .notice-title").allTextContents();
  const settled = async () => {
    await refreshPage(page);
    await waitForModule(page, noticesSettled);
  };
  const undo = () => page.locator("#toast").getByRole("button", { name: "Undo", exact: true }).click();
  const screenshot = async (name) => {
    if (!process.env.CONTROL_CONSOLE_SCREENSHOTS) return;
    await mkdir(process.env.CONTROL_CONSOLE_SCREENSHOTS, { recursive: true });
    await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, name) });
  };
  try {
    add(beta, 80 * day, "notice.b", { title: "80 days" });
    add(beta, 31 * day, "notice.b", { title: "31 days" });
    add(beta, 29 * day, "notice.b", { title: "29 days" });
    for (let i = 60; i > 0; i--) add(alpha, i * 60000, "notice.a", { title: "alpha " + i });
    await login(page, "browser-owner");
    await pageLink(page, "events");
    await page.locator(".notice-item").first().waitFor();
    await settled();

    // Retention applies to read notifications, 30 days unless chosen otherwise.
    const retention = page.locator("#events-retention");
    assert.equal(await retention.inputValue(), "30");
    await page.getByRole("button", { name: "Load older", exact: true }).click();
    await page.getByText("29 days", { exact: true }).waitFor();
    assert.equal((await titles()).length, 61);
    assert.equal(await page.getByRole("button", { name: "Load older", exact: true }).count(), 0);
    await retention.selectOption("90");
    assert.deepEqual((await titles()).slice(-3), ["29 days", "31 days", "80 days"]);
    await retention.selectOption("7");
    assert.equal((await titles()).length, 60);
    await page.reload();
    await page.locator(".notice-item").first().waitFor();
    await settled();
    assert.equal(await retention.inputValue(), "7", "The choice must survive a reload");
    assert.ok(!(await titles()).includes("29 days"));
    await retention.selectOption("30");
    await page.getByRole("button", { name: "Load older", exact: true }).click();
    await page.getByText("29 days", { exact: true }).waitFor();
    // An unread notification stays, however old it is.
    await page.evaluate(async (id) => {
      const { readState } = await import("/console/static/events.js");
      const { requestRender } = await import("/console/static/state.js");
      readState.nodes[id].seq = 1;
      requestRender();
    }, beta.id);
    assert.deepEqual((await titles()).slice(-2), ["29 days", "31 days"]);
    await page.getByRole("button", { name: "Mark all read", exact: true }).click();
    assert.ok(!(await titles()).includes("31 days"));

    // One notification, with the keyboard.
    await page.getByRole("button", { name: "Clear alpha 1", exact: true }).focus();
    await page.keyboard.press("Enter");
    assert.equal((await titles())[0], "alpha 2");
    assert.equal(await page.evaluate(() => document.activeElement.getAttribute("aria-label")), "Clear alpha 2", "Focus must move to the next notification");
    await page.keyboard.press("Enter");
    await undo();
    assert.equal((await titles())[0], "alpha 2", "Undo must bring back only the last one");
    await settled();
    assert.equal((await titles())[0], "alpha 2");

    // With a filter, what it shows.
    add(alpha, 0, "notice.a", { title: "Failed", level: "error" });
    add(beta, 0, "notice.b", { title: "Broken", level: "error" });
    await settled();
    assert.equal(await unreadCount(page), "2");
    assert.equal(await page.locator('#page-actions [data-action="notices-clear"]').textContent(), "Clear all");
    await page.getByRole("button", { name: /^Errors/ }).click();
    await page.getByRole("button", { name: "Clear shown", exact: true }).click();
    await page.locator("#toast").filter({ hasText: "2 notifications cleared" }).waitFor();
    assert.equal(await unreadCount(page), "", "Cleared notifications are not unread");
    await page.getByRole("button", { name: "Clear filters", exact: true }).click();
    assert.equal((await titles())[0], "alpha 2");

    // Everything, including what was not loaded.
    await page.getByRole("button", { name: "Clear all", exact: true }).click();
    await page.getByText("All clear", { exact: true }).waitFor();
    assert.equal(await page.getByRole("button", { name: "Load older", exact: true }).count(), 0);
    await screenshot("notifications-clear.png");
    await undo();
    assert.equal((await titles())[0], "alpha 2");
    await page.locator("#bell").click();
    await page.locator("#bell-menu").getByRole("button", { name: "Clear all", exact: true }).click();
    await page.locator("#bell-list").getByText("No notifications", { exact: true }).waitFor();
    assert.equal(await page.locator("#bell-menu").getByRole("button", { name: "Clear all", exact: true }).count(), 0);
    await page.keyboard.press("Escape");
    await page.reload();
    await page.getByText("All clear", { exact: true }).waitFor();

    // Later events are listed, also by another tab, which shares what is cleared.
    add(alpha, 0, "notice.a", { title: "After clearing" });
    const other = await context.newPage();
    await other.goto(base + "/console#events");
    await other.getByText("After clearing", { exact: true }).waitFor();
    await settled();
    assert.deepEqual(await titles(), ["After clearing"]);
    assert.equal(await unreadCount(page), "1");
    await other.getByRole("button", { name: "Clear After clearing", exact: true }).click();
    await waitForModule(page, async () => !(await import("/console/static/events.js")).notices().length);
    await other.close();
    // A new log has new numbers, and nothing of it was cleared.
    Object.assign(alpha, { epoch: "epoch-2", events: [], base: 0 });
    add(alpha, 0, "notice.a", { title: "New log" });
    await settled();
    assert.deepEqual(await titles(), ["New log"]);
    // Positions of events that the machine dropped are not kept.
    await page.getByRole("button", { name: "Clear New log", exact: true }).click();
    const cleared = async (id) => (await import("/console/static/events.js")).loadCleared()[id].also;
    assert.deepEqual(await page.evaluate(cleared, alpha.id), [1]);
    alpha.base = 1;
    add(alpha, 0, "notice.a", { title: "Second" });
    await settled();
    await page.getByRole("button", { name: "Clear Second", exact: true }).click();
    assert.deepEqual(await page.evaluate(cleared, alpha.id), [2]);

    add(alpha, 0, "notice.parsec.open", { title: "Parsec is open on G7" });
    add(beta, 0, "notice.backup", { title: "Backup failed", message: "No space left", level: "error", database: "orders", exit: 28, path: "/var/backups/orders/nightly" });
    await settled();
    for (const title of ["Parsec is open on G7", "Backup failed"])
      await page.locator(".notice-item").filter({ hasText: title }).locator(".notice-row").click();
    for (const width of [1280, 768, 390, 320]) {
      await page.setViewportSize({ width, height: 900 });
      await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
      assert.deepEqual(await page.evaluate(() =>
        [".content-scroll", ".notices", ".panel-heading", ".notice-tools", ".notice-head", ".notice-item", ".notice-row", ".notice-detail", ".notice-json", ".notice-settings"].flatMap((selector) =>
          [...document.querySelectorAll(selector)].filter((e) => e.scrollWidth > e.clientWidth + 1).map((e) => `${selector} ${e.scrollWidth} > ${e.clientWidth}`))),
      [], `Open notifications overflow at ${width}px`);
      await screenshot(`notifications-open-${width}.png`);
    }
    assert.deepEqual(writes, [], "Clearing must not change anything on a machine or the gateway");
    assert.doesNotMatch(await readStates(page), /alpha|Parsec|notice\./, "Browser storage must hold no event content");
    assert.deepEqual(errors, []);
  } finally {
    await context.close();
  }
}

// Desktop notifications are a choice, need permission, show little, and come
// from one tab only. A stand-in records what would reach the system.
async function assertDesktopNotifications(browser) {
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, colorScheme: "dark", reducedMotion: "reduce" }),
    errors = [];
  const { alpha, beta, add } = await mockNoticeFleet(context);
  await context.addInitScript(() => {
    const desktop = (window.desktop = { permission: localStorage.getItem("fixture-permission") || "default", answer: "granted", asked: 0, shown: [], focused: 0, away: false });
    window.Notification = class extends EventTarget {
      static get permission() { return desktop.permission; }
      static async requestPermission() {
        desktop.asked++;
        if (desktop.answer !== "default") desktop.permission = desktop.answer;
        if (desktop.permission === "granted") localStorage.setItem("fixture-permission", "granted");
        return desktop.answer;
      }
      constructor(title, options) {
        super();
        if (desktop.unsupported) throw new TypeError("Illegal constructor");
        this.closed = false;
        Object.assign(this, { title, options });
        desktop.shown.push(this);
      }
      close() { this.closed = true; this.dispatchEvent(new Event("close")); }
    };
    window.focus = () => { desktop.focused++; };
    // Headless pages always report focus and visibility.
    Object.defineProperty(Document.prototype, "hidden", { configurable: true, get: () => desktop.away === "hidden" });
    Document.prototype.hasFocus = () => !desktop.away;
    desktop.leave = (away) => {
      desktop.away = away;
      window.dispatchEvent(new Event(away ? "blur" : "focus"));
      document.dispatchEvent(new Event("visibilitychange"));
    };
  });
  const open = async () => {
    const page = await context.newPage();
    page.on("pageerror", (error) => errors.push(error.message));
    return page;
  };
  const page = await open();
  const leave = (tab, away) => tab.evaluate((value) => window.desktop.leave(value), away);
  const shown = (tab) => tab.evaluate(() => window.desktop.shown.map((n) => ({ title: n.title, ...n.options, closed: n.closed })));
  // What the polling timer does, without waiting for it. Background tabs get no
  // animation frames, so nothing here may wait for one.
  const poll = async (tab) => {
    await tab.evaluate(async () => {
      const { state } = await import("/console/static/state.js");
      const { refresh } = await import("/console/static/console.js");
      while (state.busy) await new Promise((resolve) => setTimeout(resolve, 10));
      await refresh();
    });
    await waitForModule(tab, async () => {
      const { noticeReads, noticeQueue, pendingAlerts } = await import("/console/static/events.js");
      return noticeReads === 0 && noticeQueue.size === 0 && pendingAlerts.size === 0;
    });
    await tab.evaluate(() => navigator.locks.request("fixture", () => new Promise((resolve) => setTimeout(resolve, 50))));
  };
  const toggle = page.getByRole("switch", { name: "Desktop notifications", exact: false });
  const hint = page.locator("#desktop-notices-hint");
  try {
    add(alpha, 60000, "notice.a", { title: "History" });
    await login(page, "browser-owner");
    await poll(page);
    assert.equal(await page.evaluate(() => window.desktop.asked), 0, "The console must not ask for permission by itself");

    // Without the choice, a background tab stays quiet and does not poll.
    await leave(page, "hidden");
    add(alpha, 0, "notice.a", { title: "Nobody asked", level: "error" });
    const quiet = alpha.reads;
    await page.evaluate(refreshConsole);
    await waitForModule(page, idle);
    assert.equal(alpha.reads, quiet);
    await leave(page, false);
    await poll(page);
    assert.deepEqual(await shown(page), []);

    // Dismissing the question leaves it off; refusing it says where to change it.
    await page.locator("#bell").click();
    assert.equal(await toggle.isChecked(), false);
    await page.evaluate(() => { window.desktop.answer = "default"; });
    await page.locator("#desktop-notices").click();
    await waitForModule(page, async () => window.desktop.asked === 1 && !(await import("/console/static/events.js")).desktopAsking);
    assert.equal(await toggle.isChecked(), false);
    assert.equal(await toggle.isEnabled(), true);
    await page.evaluate(() => { window.desktop.answer = "denied"; });
    await page.locator("#desktop-notices").click();
    await hint.filter({ hasText: "Blocked for this site" }).waitFor();
    assert.equal(await toggle.isDisabled(), true);
    assert.equal(await page.evaluate(async () => localStorage.getItem((await import("/console/static/events.js")).desktopKey())), null);
    await page.evaluate(async () => {
      Object.assign(window.desktop, { permission: "default", answer: "granted" });
      (await import("/console/static/events.js")).syncDesktopSwitch();
    });
    await page.locator("#desktop-notices").click();
    await waitForModule(page, desktopEnabled);
    assert.equal(await toggle.isChecked(), true);
    if (process.env.CONTROL_CONSOLE_SCREENSHOTS) {
      await mkdir(process.env.CONTROL_CONSOLE_SCREENSHOTS, { recursive: true });
      await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, "notifications-desktop-switch.png") });
    }
    await page.keyboard.press("Escape");

    // In front, an alert is a toast as before.
    add(alpha, 0, "notice.a", { title: "Seen here", level: "error" });
    await poll(page);
    await page.locator("#toast").filter({ hasText: "Seen here on alpha" }).waitFor();
    assert.deepEqual(await shown(page), []);

    // In the background, only alerts, and only title and machine.
    await leave(page, "hidden");
    add(alpha, 0, "notice.a", { title: "Just information" });
    await poll(page);
    assert.deepEqual(await shown(page), []);
    add(beta, 0, "notice.b", { title: "Backup failed", message: "private-message", level: "error", database: "private-data" });
    await poll(page);
    let list = await shown(page);
    assert.equal(list.length, 1);
    assert.deepEqual([list[0].title, list[0].body], ["Backup failed", "beta"]);
    assert.doesNotMatch(JSON.stringify(list), /private-/, "Messages and data must not reach the system");
    await poll(page);
    assert.equal((await shown(page)).length, 1, "An alert must not repeat");
    add(alpha, 0, "notice.a", { title: "One", level: "warning" });
    add(alpha, 0, "notice.a", { title: "Two", level: "error" });
    add(beta, 0, "notice.b", { title: "Three", level: "error" });
    await poll(page);
    list = await shown(page);
    assert.deepEqual([list.length, list[1].title, list[1].body], [2, "3 new alerts", "alpha and beta"]);

    // Clicking one leads to its notice.
    await page.evaluate(() => {
      window.desktop.leave(false);
      window.desktop.shown[0].dispatchEvent(new Event("click"));
    });
    const row = page.locator(".notice-item.open").filter({ hasText: "Backup failed" });
    await row.waitFor();
    assert.equal(await page.evaluate(() => window.desktop.focused), 1);
    assert.ok((await shown(page)).every((n) => n.closed), "Returning must clear what is still shown");

    // Visible but behind another window counts as away, also on this page.
    await leave(page, "unfocused");
    add(alpha, 0, "notice.a", { title: "Behind a window", level: "error" });
    await poll(page);
    assert.deepEqual((await shown(page)).slice(2).map((n) => n.title), ["Behind a window"]);

    // A second tab shares the choice. One of them shows an alert, and none does
    // while another console tab is in front.
    const other = await open();
    await other.goto(base + "/console#machines");
    await other.locator(".machine-table").waitFor();
    await poll(other);
    assert.equal(await other.evaluate(desktopEnabled), true);
    await leave(other, "hidden");
    await leave(page, "hidden");
    add(beta, 0, "notice.b", { title: "Only once", level: "error" });
    await Promise.all([poll(page), poll(other)]);
    const both = [...(await shown(page)), ...(await shown(other))].filter((n) => n.title === "Only once");
    assert.equal(both.length, 1, "Two background tabs must not both show an alert");
    await leave(other, false);
    add(beta, 0, "notice.b", { title: "Other tab in front", level: "error" });
    await poll(page);
    await poll(other);
    await other.locator("#toast").filter({ hasText: "Other tab in front on beta" }).waitFor();
    assert.equal([...(await shown(page)), ...(await shown(other))].some((n) => n.title === "Other tab in front"), false);
    await other.locator("#bell").click();
    await other.locator("#desktop-notices").click();
    await waitForModule(page, async () => !(await import("/console/static/events.js")).desktopNotices());
    await other.locator("#desktop-notices").click();
    await waitForModule(page, desktopEnabled);
    await other.close();

    // A browser that only has the interface turns it off and says so.
    await page.evaluate(() => { window.desktop.unsupported = true; });
    add(alpha, 0, "notice.a", { title: "Cannot be shown", level: "error" });
    await poll(page);
    await page.locator("#toast").filter({ hasText: "cannot show desktop notifications" }).waitFor();
    assert.equal(await page.evaluate(desktopEnabled), false);

    const stored = await readStates(page);
    assert.doesNotMatch(stored, /Backup failed|private-|notice\./, "Browser storage must hold no event content");
    await page.evaluate(async () => {
      const { saveDesktopChoice, showDesktopAlert, notices } = await import("/console/static/events.js");
      window.desktop.unsupported = false;
      saveDesktopChoice(true);
      await showDesktopAlert(notices().slice(0, 1).map((n) => ({ ...n, epoch: "fixture" })));
    });
    assert.equal((await shown(page)).at(-1).closed, false);
    await page.evaluate(logoutConsole);
    assert.equal((await shown(page)).at(-1).closed, true, "Signing out must remove shown notifications");
    assert.equal(await page.evaluate(desktopEnabled), false);
    assert.deepEqual(errors, []);
  } finally {
    await context.close();
  }
}
const gatewayPort = await freePort();
const nodePort = await freePort();
const base = "http://127.0.0.1:" + gatewayPort;
async function api(route, method = "GET", body, key = superkey) {
  const response = await fetch(base + route, {
    method,
    headers: {
      Authorization: "Bearer " + key,
      "Content-Type": "application/json",
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  assert.ok(
    response.ok,
    `${method} ${route}: ${response.status} ${await response.clone().text()}`,
  );
  return response.status === 204 ? null : response.json();
}
async function publishInstallers() {
  const software = (await api("/v1/admin/updates")).gateway;
  const data = Buffer.from("isolated browser installation fixture");
  const sha256 = createHash("sha256").update(data).digest("hex");
  const uploaded = await fetch(base + "/v1/admin/updates/blobs/" + sha256, {
    method: "PUT",
    headers: {
      Authorization: "Bearer " + superkey,
      "Content-Type": "application/octet-stream",
    },
    body: data,
  });
  assert.equal(uploaded.status, 204);
  await api("/v1/admin/updates", "POST", {
    // Matching running versions skip staging/restarts. These pinned test bytes
    // are only used to render installation commands, never executed.
    version: software.version,
    createdAt: new Date().toISOString(),
    assets: ["amd64", "arm64"].map((arch) => ({
      os: software.os,
      arch,
      file: `control_${software.os}_${arch}${software.os === "windows" ? ".exe" : ""}`,
      size: data.length,
      sha256,
    })),
  });
  return software.os;
}
async function login(page, username, pw = password) {
  await page.goto(base);
  await page.locator("#login-form input[name=username]").fill(username);
  await page.locator("#login-form input[name=password]").fill(pw);
  await page.getByRole("button", { name: "Sign in", exact: false }).click();
  await page.locator("#app").waitFor({ state: "visible" });
}

// Hold a real browser request until the test chooses its response order.
async function holdRequest(page, pattern, method) {
  let received;
  const pending = new Promise((resolve) => { received = resolve; });
  const handler = (route) => {
    if (route.request().method() === method) received(route);
    else return route.fallback();
  };
  await page.route(pattern, handler);
  return {
    pending,
    remove: () => page.unroute(pattern, handler),
  };
}

// Owner labels are edited from the drawer, keep their origin visible, and send
// one patch with only the differences to the real gateway.
async function assertOwnerLabels(page, token) {
  const patches = [];
  const record = (request) => {
    if (request.method() === "PATCH" && request.url().includes("/console/api/fleet/nodes/"))
      patches.push(request.postDataJSON());
  };
  page.on("request", record);
  const drawerLabels = () => page.locator("#dialog .labels .label-chip").allTextContents();
  const openDrawer = async () => {
    await page.getByRole("button", { name: "renamed-worker", exact: true }).click();
    await page.getByRole("dialog", { name: "renamed-worker", exact: true }).waitFor();
  };
  try {
    await openDrawer();
    assert.deepEqual((await drawerLabels()).sort(), ["gpu=none", "zone=lab"]);
    await page.getByRole("button", { name: "Edit labels for renamed-worker", exact: true }).click();
    await page.getByRole("dialog", { name: "Labels for renamed-worker", exact: true }).waitFor();
    const gpu = page.getByLabel("Value for gpu", { exact: true }),
      zone = page.getByLabel("Value for zone", { exact: true });
    assert.equal(await gpu.inputValue(), "none");
    assert.equal(await zone.inputValue(), "lab");
    await page.getByRole("button", { name: "Remove zone", exact: true }).click();
    await page.mouse.click(10, 100);
    assert.ok(await zone.isDisabled(), "A pending removal must protect the form from backdrop clicks");
    await gpu.fill("a100");
    await page.getByRole("button", { name: "Add label", exact: true }).click();
    const key = page.getByPlaceholder("Key", { exact: true }).and(page.locator("input:not([readonly])"));
    await key.fill("bad key");
    await page.getByLabel("Label value", { exact: true }).fill("render");
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#modal-form .form-error").filter({ hasText: "for the key" }).waitFor();
    assert.equal(patches.length, 0, "Invalid labels must not be sent");
    await key.fill("pool");
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.equal(patches.length, 1, "Saving labels must send one patch");
    assert.deepEqual(patches[0], { labels: { set: { pool: "render", gpu: "a100" }, remove: ["zone"] } });
    const directory = await api("/v1/nodes", "GET", undefined, token);
    const worker = directory.find((n) => n.name === "renamed-worker");
    assert.deepEqual(worker.labels, { pool: "render", gpu: "a100" });
    assert.deepEqual(worker.nodeLabels, { zone: "lab", gpu: "none" });
    assert.deepEqual(worker.removedLabels, ["zone"]);
    await until(async () => {
      await page.evaluate(refreshConsole, true);
      return page.evaluate(async () => (await import("/console/static/state.js")).state.snapshot?.nodes.some((n) => n.ownerLabels?.pool === "render"));
    }, "Snapshot did not include owner labels");
    await openDrawer();
    assert.deepEqual((await drawerLabels()).sort(), ["gpu=a100owner", "pool=renderowner", "zone=labremoved"]);
    assert.equal(
      await page.locator("#dialog .label-chip.owner", { hasText: "gpu=a100" }).getAttribute("title"),
      "Set by the fleet owner; the node reports gpu=none",
    );
    // Undoing a local edit and saving must leave existing overrides alone.
    await page.getByRole("button", { name: "Edit labels for renamed-worker", exact: true }).click();
    assert.equal(await gpu.inputValue(), "a100");
    assert.ok(await zone.isDisabled());
    await page.getByRole("button", { name: "Remove pool", exact: true }).click();
    await page.getByRole("button", { name: "Restore pool", exact: true }).click();
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.equal(patches.length, 1, "An unchanged label form must not send a patch");
    await openDrawer();
    await page.getByRole("button", { name: "Edit labels for renamed-worker", exact: true }).click();
    await page.getByRole("button", { name: "Use node value: none", exact: true }).click();
    assert.equal(await gpu.inputValue(), "none");
    await page.getByRole("button", { name: "Remove pool", exact: true }).click();
    await page.getByRole("button", { name: "Restore zone", exact: true }).click();
    assert.ok(await zone.isEnabled());
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.equal(patches.length, 2);
    assert.deepEqual(patches[1].labels.reset.sort(), ["gpu", "pool", "zone"]);
    const reset = (await api("/v1/nodes", "GET", undefined, token)).find((n) => n.name === "renamed-worker");
    assert.deepEqual(reset.labels, { zone: "lab", gpu: "none" });
    assert.equal(reset.ownerLabels, undefined);
    await pageLink(page, "activity");
    await page.locator("tr").filter({ hasText: "Changed machine labels" }).first().waitFor();
    await pageLink(page, "machines");
    await page.locator("#machine-search").fill("renamed-worker");
  } finally {
    page.off("request", record);
  }
}

// An open details drawer follows refreshed snapshots, such as labels changed
// through the CLI's bearer API, without reopening. Refreshes keep focus and
// scroll, leave unchanged markup alone, wait for a menu opened from the
// drawer, and never replace another dialog.
async function assertDrawerRefresh(page, token) {
  const id = (await api("/v1/nodes", "GET", undefined, token)).find((n) => n.name === "renamed-worker").id;
  const setLabels = (labels) => api("/v1/fleet/nodes/" + id, "PATCH", { labels }, token);
  const drawer = page.getByRole("dialog", { name: "renamed-worker", exact: true });
  const chips = () => page.locator("#dialog .labels .label-chip").allTextContents();
  const refreshUntil = (check, message) =>
    until(async () => {
      await page.evaluate(refreshConsole, true);
      return check();
    }, message);
  const edit = page.getByRole("button", { name: "Edit labels for renamed-worker", exact: true });
  try {
    await page.getByRole("button", { name: "renamed-worker", exact: true }).click();
    await drawer.waitFor();
    await edit.focus();
    const scroll = await page.evaluate(() => {
      const d = document.getElementById("dialog");
      d.scrollTop = d.scrollHeight;
      return d.scrollTop;
    });
    // Unchanged snapshots leave the drawer's nodes in place. The worker samples
    // its resources every 15 seconds, so the snapshot is held still for this:
    // a live one can legitimately differ from the one the drawer was opened with.
    const frozen = await (await page.request.get(base + "/console/api/status")).json();
    const still = (route) => route.fulfill({ json: frozen });
    await page.route("**/console/api/status", still);
    try {
      await refreshPage(page);
      const kept = await page.locator("#dialog .drawer-section").first().elementHandle();
      await refreshPage(page);
      assert.ok(await kept.evaluate((node) => node.isConnected), "An unchanged refresh replaced the drawer");
    } finally {
      await page.unroute("**/console/api/status", still);
    }

    await setLabels({ set: { cli: "1" } });
    await refreshUntil(async () => (await chips()).includes("cli=1owner"), "Open drawer did not show a label set through the API");
    assert.ok(await drawer.isVisible(), "The drawer closed during refresh");
    assert.equal(
      await page.evaluate(() => document.activeElement?.getAttribute("aria-label")),
      "Edit labels for renamed-worker",
      "Refresh moved keyboard focus",
    );
    assert.equal(await page.evaluate(() => document.getElementById("dialog").scrollTop), scroll, "Refresh reset the drawer scroll");

    // A menu opened from the drawer is anchored to its button; the drawer
    // waits for it to close before updating.
    await page.getByRole("button", { name: "More actions for renamed-worker", exact: true }).click();
    await page.locator("#machine-menu").waitFor();
    await setLabels({ set: { menu: "open" } });
    await until(async () => {
      await page.evaluate(refreshConsole, true);
      return page.evaluate(async () => (await import("/console/static/state.js")).state.snapshot?.nodes.some((n) => n.ownerLabels?.menu === "open"));
    }, "Snapshot did not include the label set while the menu was open");
    assert.ok(await page.locator("#machine-menu").evaluate((menu) => menu.matches(":popover-open")), "Refresh closed the drawer menu");
    assert.ok(!(await chips()).includes("menu=openowner"), "Drawer updated under an open menu");
    await page.keyboard.press("Escape");
    await page.locator("#machine-menu").waitFor({ state: "hidden" });
    assert.ok(await drawer.isVisible(), "Closing the menu closed the drawer");
    await refreshUntil(async () => (await chips()).includes("menu=openowner"), "Drawer did not update after its menu closed");

    // Another dialog replaces the drawer and is never overwritten by it.
    await edit.click();
    await page.getByRole("dialog", { name: "Labels for renamed-worker", exact: true }).waitFor();
    const owner = page.getByLabel("Value for cli", { exact: true });
    await owner.fill("draft");
    await setLabels({ set: { later: "1" } });
    await until(async () => {
      await page.evaluate(refreshConsole, true);
      return page.evaluate(async () => (await import("/console/static/state.js")).state.snapshot?.nodes.some((n) => n.ownerLabels?.later === "1"));
    }, "Snapshot did not include the label set under the editor");
    assert.equal(await owner.inputValue(), "draft", "Refresh replaced the label editor");
    await page.keyboard.press("Escape");
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.equal(await page.evaluate(async () => (await import("/console/static/state.js")).state.details), null, "A closed drawer still receives refreshes");
  } finally {
    await setLabels({ reset: ["cli", "menu", "later"] });
  }
}

// A console opened in a background tab loads its machine list without being
// shown or refreshed by hand. The tab reports itself hidden before any console
// script runs; the real fixture machine is temporarily renamed "ubuntu".
async function assertBackgroundTabLoad(context, token) {
  const worker = (await api("/v1/nodes", "GET", undefined, token)).find((n) => n.name === "renamed-worker");
  const rename = (name) => api("/v1/fleet/nodes/" + worker.id, "PATCH", { name }, token);
  await rename("ubuntu");
  const page = await context.newPage();
  try {
    await page.addInitScript(() => {
      Object.defineProperty(Document.prototype, "hidden", { configurable: true, get: () => true });
      Object.defineProperty(Document.prototype, "visibilityState", { configurable: true, get: () => "hidden" });
    });
    const held = await holdRequest(page, "**/console/api/status", "GET");
    await page.goto(base + "/console#machines");
    let timer;
    const route = await Promise.race([
      held.pending,
      new Promise((_, reject) => {
        timer = setTimeout(() => reject(new Error("A hidden console never requested fleet data")), 15000);
      }),
    ]).finally(() => clearTimeout(timer));
    assert.equal(await page.evaluate(() => document.hidden), true, "The test tab must report itself hidden");
    // Until data arrives the Machines page says it is loading, not empty.
    await page.locator("#page-content .empty").filter({ hasText: "Loading your fleet" }).waitFor();
    assert.equal(await page.getByText("No machines registered").count(), 0, "Loading was shown as an empty fleet");
    assert.equal(await page.locator(".result-count").textContent(), "", "Loading showed a machine count");
    await route.continue();
    await held.remove();
    // No Refresh click: the initial load alone fills the list.
    await page.getByRole("button", { name: "ubuntu", exact: true }).waitFor();
    assert.equal(await page.getByText("Loading your fleet").count(), 0);
  } finally {
    await page.close();
    await rename("renamed-worker");
  }
}

// Aborts console.js, so only what applies before the first paint can set colors.
async function assertFirstPaintTheme(browser) {
  for (const { stored, system, want } of [
    { stored: "light", system: "dark", want: "light" },
    { stored: "dark", system: "light", want: "dark" },
    { stored: "", system: "light", want: "light" },
    { stored: "", system: "dark", want: "dark" },
  ]) {
    const context = await browser.newContext({ colorScheme: system });
    try {
      const page = await context.newPage();
      await page.route("**/console/static/console.js", (route) => route.abort());
      if (stored) await page.addInitScript((theme) => localStorage.setItem("control-theme", theme), stored);
      await page.goto(new URL("/login", base).href);
      assert.deepEqual(
        await page.evaluate(() => ({
          theme: document.documentElement.dataset.theme,
          canvas: document.querySelector("meta[name=color-scheme]").getAttribute("content"),
          background: getComputedStyle(document.body).backgroundColor,
        })),
        { theme: want, canvas: want, background: want === "light" ? "rgb(246, 248, 251)" : "rgb(16, 19, 25)" },
        `Theme before console.js runs, stored ${stored || "system"} on a ${system} system`,
      );
    } finally {
      await context.close();
    }
  }
}
async function assertAsyncConsoleOwnership(browser) {
  const context = await browser.newContext();
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const keys = [{ id: "async-key", name: "Async fixture key", role: "common", permissions: ["discover","enroll"], createdAt: new Date().toISOString() }];
  await page.route("**/console/api/fleet/keys", (route) =>
    route.request().method() === "GET" ? route.fulfill({ json: keys }) : route.fallback());
  try {
    await login(page, "browser-owner");
    await pageLink(page, "keys");
    await page.getByText("Async fixture key", { exact: true }).waitFor();
    for (const status of [204, 409]) {
      const held = await holdRequest(page, "**/console/api/fleet/keys/async-key", "PATCH");
      await keyAction(page, page.locator("tr").filter({hasText: "Async fixture key"}), "Rename");
      const submitted = await page.locator("#modal-form button[type=submit]").elementHandle();
      await submitted.click();
      const request = await held.pending;
      await page.mouse.click(10, 100);
      assert.ok(await page.locator("#modal-form").isVisible(), "An unchanged form is still protected during submission");
      await page.locator("#modal-form [data-action=close]").click();
      await page.getByRole("button", { name: "Create key", exact: false }).click();
      await request.fulfill({ status, body: status === 409 ? "name has an existing invitation" : undefined });
      await page.waitForFunction((button) => !button.disabled, submitted);
      assert.equal(await page.locator("#dialog-title").textContent(), "Create fleet key");
      assert.equal(await page.locator("#modal-form .form-error").textContent(), "");
      assert.equal(await page.locator("#force-confirm").count(), 0);
      await page.locator("#modal-form [data-action=close]").click();
      await held.remove();
    }

    for (const outcome of ["success", "expiry", "logout", "uncertain"]) {
      if (outcome === "logout" || outcome === "uncertain") {
        if (outcome === "uncertain") await login(page, "browser-owner");
        await pageLink(page, "keys");
      }
      const held = await holdRequest(page, "**/console/api/fleet/keys/issue", "POST");
      await page.getByRole("button", { name: "Create key", exact: false }).click();
      await page.locator("#modal-form input[name=name]").fill("Private pending name");
      const submitted = await page.locator("#modal-form button[type=submit]").elementHandle();
      await submitted.click();
      const request = await held.pending;
      assert.equal(await page.locator("#modal-form [data-action=close]").isDisabled(), true);
      await page.keyboard.press("Escape");
      await page.getByRole("button", { name: "Close dialog", exact: true }).click();
      assert.equal(await page.locator("#dialog").isVisible(), true, "Pending issuance must resist dismissal");
      if (outcome === "expiry") {
        await waitForModule(page, idle);
        await page.route("**/console/api/status", (route) => route.fulfill({ status: 401, body: "session expired" }));
        await page.evaluate(refreshConsole, true);
        await page.locator("#login").waitFor({ state: "visible" });
        await page.unroute("**/console/api/status");
        // Sign in without navigation so the old response still reaches its callback.
        await page.locator("#login-form input[name=username]").fill("browser-owner");
        await page.locator("#login-form input[name=password]").fill(password);
        await page.getByRole("button", { name: "Sign in", exact: false }).click();
        await page.locator("#app").waitFor({ state: "visible" });
      } else if (outcome === "logout") {
        // Another session transition may occur while a credential reply is in flight.
        await page.evaluate(logoutConsole);
      }
      if (outcome === "uncertain") await request.abort("failed");
      else await request.fulfill({ json: { token: "ctl_async_private_token" } });
      await page.waitForFunction((button) => !button.disabled, submitted);
      if (outcome === "success") {
        await page.mouse.click(10, 100);
        assert.equal(await page.locator("#secret-value").textContent(), "ctl_async_private_token");
        await page.getByRole("button", { name: "Done", exact: true }).click();
      } else if (outcome === "uncertain") {
        assert.match(await page.locator("#modal-form .form-error").textContent(), /may have completed/);
        assert.equal(await page.locator("#secret-value").count(), 0);
        await page.locator("#modal-form [data-action=close]").click();
      } else {
        assert.equal(await page.locator("#dialog").isVisible(), false);
        assert.equal(await page.locator("#secret-value").count(), 0);
        assert.ok(!(await page.locator("body").textContent()).includes("Private pending name"));
      }
      await held.remove();
    }
    assert.deepEqual(errors, []);
  } finally {
    await context.close();
  }
}

async function assertAuditRequestOwnership(browser) {
  const context = await browser.newContext();
  const page = await context.newPage();
  let newest = 100;
  const event = (id, category = "key") => ({
    id, at: new Date().toISOString(), userId: "fixture", actor: "fixture",
    via: "browser", action: `${category}.create`, target: `${category}-${id}`,
  });
  await page.route("**/console/api/audit?*", (route) => {
    const query = new URL(route.request().url()).searchParams;
    const category = query.get("category") || "key";
    const top = query.has("before") ? Number(query.get("before")) - 1 : newest;
    const count = Math.min(100, top);
    return route.fulfill({ json: {
      events: Array.from({ length: count }, (_, i) => event(top - i, category)),
      next: top > 100 ? top - 99 : 0,
    } });
  });
  try {
    await login(page, "browser-owner");
    await pageLink(page, "activity");
    await page.getByText("key-100", { exact: true }).waitFor();
    newest = 250;
    await page.evaluate(refreshConsole, true);
    assert.equal(await page.locator("tbody tr").count(), 100);
    await page.getByRole("button", { name: "Load older", exact: true }).click();
    await page.getByText("key-150", { exact: true }).waitFor();
    await page.getByRole("button", { name: "Load older", exact: true }).click();
    await page.getByText("key-1", { exact: true }).waitFor();
    assert.equal(await page.locator("tbody tr").count(), 250, "Burst reset must leave every event reachable");

    const held = await holdRequest(page, "**/console/api/audit?*", "GET");
    await page.evaluate(async () => { void (await import("/console/static/console.js")).refresh(true); });
    const stale = await held.pending;
    await page.locator("#audit-category").selectOption("machine");
    await held.remove();
    await stale.fulfill({ json: { events: [event(999)], next: 0 } });
    await page.getByText("machine-250", { exact: true }).waitFor();
    assert.equal(await page.getByText("key-999", { exact: true }).count(), 0);

    const olderHeld = await holdRequest(page, "**/console/api/audit?*", "GET");
    const olderButton = await page.getByRole("button", { name: "Load older", exact: true }).elementHandle();
    await olderButton.click();
    const older = await olderHeld.pending;
    await olderHeld.remove();
    await page.locator("#audit-category").selectOption("key");
    await page.getByText("key-250", { exact: true }).waitFor();
    await older.fulfill({ json: { events: [event(149, "machine")], next: 149 } });
    await page.waitForFunction((button) => !button.disabled, olderButton);
    assert.equal(await page.getByText("machine-149", { exact: true }).count(), 0);
  } finally {
    await context.close();
  }
}
// Shared access-lock fixtures. IDs are immutable and deliberately differ from
// display names; one name is markup that must render as text.
const lockIds = {
  key: "key-orchestrator-0001",
  accountKey: "key-account-0002",
  worker: "machine-worker-0001",
  other: "machine-other-0002",
  missing: "machine-retired-0099",
};
const lockKeyName = 'CI runner <img src=x onerror="alert(1)">';
function lockFixture(overrides = {}) {
  return {
    enabled: true,
    revision: 7,
    globalEnabled: false,
    allowances: [
      { id: "allow-key", keyId: lockIds.key, allMachines: true, machineIds: [], expiresAt: new Date(Date.now() + 2 * 3600000).toISOString() },
      { id: "allow-selected", keyId: lockIds.accountKey, allMachines: false, machineIds: [lockIds.worker, lockIds.missing] },
    ],
    keys: [{ id: lockIds.key, name: lockKeyName, role: "orchestrator" }, { id: lockIds.accountKey, name: "account", role: "user" }],
    machines: [{ id: lockIds.worker, name: "gpu-worker" }, { id: lockIds.other, name: "mac-worker" }],
    updateRequired: [{ id: lockIds.other, name: "mac-worker" }],
    ...overrides,
  };
}

// An in-browser stand-in for the lock API with revision checks. Successful
// mutations reply 204 so the console must reload instead of trusting a body.
// `next` injects one outcome: "abort" loses the reply after applying the
// change; {status, body} rejects without applying it.
async function routeLock(page, server) {
  const match = (url) => url.pathname.startsWith("/console/api/fleet/vault") || url.pathname === "/console/api/admin/vault";
  const handler = async (route) => {
    const request = route.request(),
      url = new URL(request.url()),
      method = request.method(),
      global = url.pathname === "/console/api/admin/vault",
      target = global ? server.global : server.fleet;
    if (method === "GET") {
      const failure = global ? server.failGlobal : server.failFleet;
      if (failure) return route.fulfill({ status: 503, body: failure });
      return route.fulfill({ json: target });
    }
    const body = request.postDataJSON();
    server.attempts.push({ method, path: url.pathname, body });
    const injected = server.next;
    server.next = null;
    if (injected && injected !== "abort") return route.fulfill({ status: injected.status, body: injected.body });
    if (body?.revision !== target.revision)
      return route.fulfill({ status: 409, body: global ? "gateway lock changed; reload before editing" : "fleet lock changed; reload before editing" });
    server.writes.push({ method, path: url.pathname, body });
    target.revision++;
    if (method === "PUT") {
      target.enabled = body.enabled;
      delete target.pausedUntil;
      if (body.pauseSeconds) target.pausedUntil = new Date(Date.now() + body.pauseSeconds * 1000).toISOString();
      if (global) {
        server.fleet.globalEnabled = target.enabled;
        server.fleet.globalPausedUntil = target.pausedUntil;
      }
    } else if (method === "POST") {
      target.allowances.push({
        id: "allow-" + target.revision, keyId: body.keyId,
        allMachines: body.allMachines, machineIds: body.machineIds,
        expiresAt: body.ttlSeconds ? new Date(Date.now() + body.ttlSeconds * 1000).toISOString() : undefined,
      });
    } else if (method === "DELETE") {
      const id = decodeURIComponent(url.pathname.split("/").pop());
      target.allowances = target.allowances.filter((a) => a.id !== id);
    }
    if (injected === "abort") return route.abort("failed");
    return route.fulfill({ status: 204 });
  };
  await page.route(match, handler);
  return () => page.unroute(match, handler);
}
function lockServer(fleet, global = null) {
  return { fleet, global, writes: [], attempts: [], next: null, failFleet: "", failGlobal: "" };
}
async function submitModal(page) {
  await page.locator("#modal-form button[type=submit]").click();
}
async function modalError(page, text) {
  await page.locator("#modal-form .form-error").filter({ hasText: text }).waitFor();
}
async function lockSummary(page) {
  return (await page.locator(".lock-status").innerText()).replace(/\s+/g, " ");
}

// Owner view: enforcement scope, escaped identities, every lock transition,
// allowance validation and payloads, conflicts, uncertain replies, and the
// orchestrator key type, all against the shared fixtures.
async function assertAccessLockFixtures(browser) {
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const server = lockServer(lockFixture());
  const unroute = await routeLock(page, server);
  try {
    await login(page, "browser-owner");
    await pageLink(page, "lock");
    await page.locator("#lock-enforcement").filter({ hasText: /^Locked$/ }).waitFor();
    let summary = await lockSummary(page);
    assert.equal(summary, "Locked New work on this fleet's workers needs a matching allowance. 2 allowances are active. Enforced by this fleet's lock.");
    assert.equal(await page.locator("img").count(), 0, "Identity names must not become markup");
    await page.getByText(lockKeyName, { exact: true }).first().waitFor();
    const selectedRow = page.locator('tr[data-allowance="allow-selected"]');
    assert.match(await selectedRow.innerText(), /Fleet account key/);
    assert.match(await selectedRow.innerText(), /gpu-worker/);
    assert.match(await selectedRow.innerText(), new RegExp(lockIds.missing + "\\s+Not registered"), "Unknown worker IDs must stay visible");
    assert.match(await selectedRow.innerText(), /No expiration/);
    assert.match(await page.locator('tr[data-allowance="allow-key"]').innerText(), /All workers[\s\S]*in 1h 5\dm|All workers[\s\S]*in 2h 0m/);
    assert.equal(await page.locator('[data-id="global"]').count(), 0, "Fleet owners must not get operator controls");
    assert.equal(await page.locator(".lock-scopes").count(), 0, "A single switch needs no scope rows");
    assert.deepEqual(await page.locator(".lock-summary .lock-actions button").allTextContents(), ["Pause fleet lock", "Turn off fleet lock"]);
    assert.equal(await page.locator('.lock-status button, [role="status"] button').count(), 0, "Controls stay outside the live status");
    assert.equal(await page.getByText(/Orchestrators that share an access key/).count(), 0);
    assert.equal((await page.locator(".lock-updates").innerText()).replace(/\s+/g, " "),
      "1 worker needs an update to enforce the lock: mac-worker. Until then they accept no new work. Managed workers update automatically when they next connect.",
      "Outdated workers are named instead of blocking the lock");

    // A custom pause beyond the gateway bound is rejected before sending.
    await page.locator('[data-action="lock-pause"][data-id="fleet"]').click();
    await page.locator("#modal-form select[name=pause]").selectOption("custom");
    await page.locator("#modal-form input[name=pauseAmount]").fill("366");
    await page.locator("#modal-form select[name=pauseUnit]").selectOption("86400");
    await submitModal(page);
    await modalError(page, "at most 365 days");
    assert.equal(server.attempts.length, 0);
    await page.locator("#modal-form input[name=pauseAmount]").fill("90");
    await page.locator("#modal-form select[name=pauseUnit]").selectOption("60");
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1).body, { revision: 7, enabled: true, pauseSeconds: 5400 });
    await page.locator("#lock-enforcement").filter({ hasText: /^Unlocked$/ }).waitFor();
    assert.match(await lockSummary(page), /^Unlocked Keys that can run work .* Allowances apply only while locked\. This fleet's lock is paused\. Enforcement resumes automatically .*\(in 1h 2\dm\)/);

    // An active gateway minimum keeps the paused fleet locked.
    server.fleet.globalEnabled = true;
    await refreshPage(page);
    summary = await lockSummary(page);
    assert.match(summary, /^Locked New work .* Enforced by the gateway minimum, which only a gateway administrator can change\. This fleet's own lock is paused until .*\(in 1h 2\dm\)\.$/);
    await page.locator('[data-action="lock-enable"][data-id="fleet"]').filter({ hasText: "Lock this fleet" }).click();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1).body, { revision: 8, enabled: true }, "Lock now must clear the pause without a duration");
    await page.locator("#lock-enforcement").filter({ hasText: /^Locked$/ }).waitFor();
    await until(async () => /Enforced by the gateway minimum and this fleet's lock/.test(await lockSummary(page)), "Both enforcement sources were not shown");
    await page.locator('[data-action="lock-disable"][data-id="fleet"]').click();
    await page.getByText("The gateway minimum is active and still locks this fleet.", { exact: false }).waitFor();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1).body, { revision: 9, enabled: false });
    await until(async () => /This fleet's own lock is off\.$/.test(await lockSummary(page)), "The inherited lock did not show the fleet switch as off");
    await page.locator('[data-action="lock-enable"][data-id="fleet"]').filter({ hasText: "Lock this fleet" }).waitFor();

    // An unreported gateway minimum is never presented as unlocked.
    server.fleet.globalEnabled = undefined;
    await refreshPage(page);
    await page.locator("#lock-enforcement").filter({ hasText: /^Not confirmed$/ }).waitFor();
    assert.match(await lockSummary(page), /may still need an allowance\. The gateway did not report the gateway minimum\.$/);

    // An elapsed pause is enforced even before the gateway reports it.
    Object.assign(server.fleet, { enabled: true, globalEnabled: false, pausedUntil: new Date(Date.now() - 1000).toISOString() });
    await refreshPage(page);
    await page.locator("#lock-enforcement").filter({ hasText: /^Locked$/ }).waitFor();

    // Allowances need a server-reported caller and at least one worker.
    await page.locator('.panel-heading [data-action="allowance-add"]').click();
    const credentialSelect = page.locator("#modal-form select[name=keyId]");
    assert.match(await credentialSelect.locator(`option[value="${lockIds.accountKey}"]`).textContent(), /Fleet account key/);
    assert.equal(await page.locator("#modal-form [name=ownerId]").count(), 0);
    await submitModal(page);
    await modalError(page, "Choose an access key.");
    assert.equal(await page.locator("#allowance-machines").isHidden(), true);
    await page.locator("#modal-form select[name=keyId]").selectOption(lockIds.key);
    await page.locator("#modal-form select[name=scope]").selectOption("selected");
    await page.locator("#allowance-machines").waitFor();
    await submitModal(page);
    await modalError(page, "Select at least one worker.");
    assert.equal(server.attempts.length, 3);
    await page.locator("#allowance-machines label").filter({ hasText: "gpu-worker" }).locator("input").check();
    await page.locator("#modal-form select[name=expiry]").selectOption("custom");
    await page.locator("#modal-form input[name=expiryAmount]").fill("2");
    await page.locator("#modal-form select[name=expiryUnit]").selectOption("86400");
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1), {
      method: "POST", path: "/console/api/fleet/vault/allowances",
      body: { revision: 10, keyId: lockIds.key, allMachines: false, machineIds: [lockIds.worker], ttlSeconds: 172800 },
    });
    await page.locator('tr[data-allowance="allow-11"]').waitFor();
    await page.locator('.panel-heading [data-action="allowance-add"]').click();
    await credentialSelect.selectOption(lockIds.accountKey);
    await page.locator("#modal-form select[name=expiry]").selectOption("never");
    await page.locator("#allowance-indefinite").waitFor();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1).body, { revision: 11, keyId: lockIds.accountKey, allMachines: true, machineIds: [] },
      "Indefinite allowances must omit ttlSeconds");

    await page.locator('tr[data-allowance="allow-12"]').waitFor();
    assert.equal(await page.locator("tr[data-refused]").count(), 0, "Keys with an allowance are not listed as refused");
    await page.locator('[data-action="allowance-revoke"][data-id="allow-key"]').click();
    await page.getByText("Revoke the allowance for key " + lockKeyName + " on all workers.", { exact: false }).waitFor();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1), { method: "DELETE", path: "/console/api/fleet/vault/allowances/allow-key", body: { revision: 12 } });
    await page.locator('tr[data-allowance="allow-key"]').waitFor({ state: "detached" });

    // A change made elsewhere is a revision conflict that is never resent.
    await page.locator('[data-action="lock-pause"][data-id="fleet"]').click();
    server.fleet.revision += 5;
    let attempts = server.attempts.length;
    await submitModal(page);
    await modalError(page, "changed after this dialog opened");
    await submitModal(page);
    await modalError(page, "Close this dialog and review");
    assert.equal(server.attempts.length, attempts + 1, "A stale revision must not be resent");
    await page.locator("#modal-form [data-action=close]").click();

    // Other conflicts are definite rejections with the gateway's reason.
    await refreshPage(page);
    await page.locator('[data-action="lock-disable"][data-id="fleet"]').click();
    server.next = { status: 409, body: "lock change refused: fixture-reason" };
    attempts = server.attempts.length;
    await submitModal(page);
    await modalError(page, "fixture-reason");
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.equal(server.attempts.length, attempts + 2, "A definite rejection may be corrected and retried");

    // A lost reply may have applied the change; the dialog asks for a reload.
    await refreshPage(page);
    await page.locator('.panel-heading [data-action="allowance-add"]').click();
    await page.locator("#modal-form select[name=keyId]").selectOption(lockIds.accountKey);
    server.next = "abort";
    attempts = server.attempts.length;
    await submitModal(page);
    await modalError(page, "may have completed");
    await submitModal(page);
    await modalError(page, "Reload the access lock to check");
    assert.equal(server.attempts.length, attempts + 1, "An uncertain allowance must not be replayed");
    await page.locator("#modal-form [data-action=close]").click();

    server.failFleet = "Fleet lock unavailable.";
    await refreshPage(page);
    assert.match(await page.locator("#stale-banner").textContent(), /^Fleet lock unavailable\./);
    server.failFleet = "";
    await refreshPage(page);
    assert.equal(await page.locator("#stale-banner").isHidden(), true);

    await page.setViewportSize({ width: 390, height: 844 });
    assert.ok(await page.locator("#app").evaluate((element) => element.scrollWidth <= element.clientWidth), "The lock page must fit narrow screens");
    if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
      await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, "access-lock-mobile.png"), fullPage: true });
    await page.setViewportSize({ width: 1440, height: 1000 });
    if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
      await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, "access-lock.png"), fullPage: true });

    // Each optional permission can be unchecked independently.
    const issued = [];
    const keys = [
      { id: "fixture-common", name: "Common fixture", role: "common", permissions: ["discover","enroll"], createdAt: new Date().toISOString() },
      { id: "fixture-orchestrator", name: "Orchestrator fixture", role: "orchestrator", permissions: ["discover","run"], createdAt: new Date().toISOString() },
      { id: "fixture-account", name: "Account fixture", role: "user", permissions: ["discover","enroll","run","manage-fleet"], createdAt: new Date().toISOString() },
      { id: "d".repeat(32), name: "K".repeat(128), role: "discovery", permissions: ["discover"], revoked: true, createdAt: new Date().toISOString() },
    ];
    const keyRoute = (route) => {
      if (route.request().method() === "GET") return route.fulfill({ json: keys });
      issued.push(route.request().postDataJSON());
      return route.fulfill({ json: { token: "ctl_fixture_" + issued.length } });
    };
    await page.route("**/console/api/fleet/keys", keyRoute);
    await page.route("**/console/api/fleet/keys/issue", keyRoute);
    try {
      await pageLink(page, "keys");
      const orchestratorRow = page.locator("tr").filter({ hasText: "Orchestrator fixture" });
      await orchestratorRow.getByText("Run work", { exact: true }).waitFor();
      const account = page.locator("tr").filter({hasText: "Account fixture"});
      await account.getByText(/Manage fleet/).waitFor();
      const table = page.locator(".keys-table");
      assert.doesNotMatch(await table.innerText(), /Discover machines/);
      const longKey = table.locator("tr").filter({hasText: "K".repeat(128)});
      await longKey.getByText("No additional permissions").waitFor();
      for (const width of [1440, 768, 390, 320]) {
        await page.setViewportSize({width, height: 844});
        assert.ok(await table.evaluate((el) => el.parentElement.scrollWidth <= el.parentElement.clientWidth + 1 &&
          document.documentElement.scrollWidth <= innerWidth + 1), `Access keys overflow at ${width}px`);
        const trigger = longKey.getByRole("button", {name: /^Actions for /});
        // Opening is a separate interaction after resize and focus scroll.
        // Both events intentionally dismiss an already-open row menu. Focus
        // scrolls by itself and, unlike an explicit scroll, retries when polling
        // replaces the row.
        await trigger.focus();
        await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
        await trigger.press("ArrowDown");
        const menu = page.getByRole("menu", {name: /^Actions for K/});
        await menu.waitFor();
        assert.deepEqual(await menu.getByRole("menuitem").allTextContents(), ["Rename", "Reactivate", "Remove"]);
        const rect = await menu.boundingBox();
        assert.ok(rect && rect.x >= 0 && rect.x + rect.width <= width, `Key menu outside ${width}px viewport`);
        await page.keyboard.press("Escape");
        assert.ok(await focusMatches(page, '.keys-table [aria-label^="Actions for K"]'));
      }
      await page.setViewportSize({width: 1440, height: 1000});
      await orchestratorRow.getByRole("button", {name: "Actions for Orchestrator fixture"}).click();
      const keyMenu = page.getByRole("menu", {name: "Actions for Orchestrator fixture"});
      await keyMenu.getByRole("menuitem", {name: "Revoke"}).focus();
      keys[1].revoked = true;
      await refreshPage(page);
      assert.deepEqual(await keyMenu.getByRole("menuitem").allTextContents(), ["Rename", "Reactivate", "Remove"]);
      await page.keyboard.press("Escape");
      await page.getByRole("button", { name: "Create key", exact: false }).click();
      const fleetManager = page.getByLabel("Manage fleet", {exact:true});
      assert.equal(await page.getByRole("dialog").getByRole("checkbox").count(), 3);
      assert.equal(await fleetManager.isChecked(), false);
      await page.locator("#modal-form input[name=name]").fill("CI runner");
      await page.getByLabel("Enroll machines", {exact:true}).uncheck();
      await submitModal(page);
      await page.getByRole("dialog", { name: "Save your new key", exact: true }).waitFor();
      await page.getByRole("button", { name: "Done", exact: true }).click();
      await page.getByRole("button", { name: "Create key", exact: false }).click();
      await page.getByLabel("Run work", {exact:true}).uncheck();
      await page.getByLabel("Enroll machines", {exact:true}).uncheck();
      await fleetManager.check();
      await page.locator("#modal-form input[name=name]").fill("Fleet manager");
      await submitModal(page);
      await page.getByRole("dialog", { name: "Save your new key", exact: true }).waitFor();
      await page.getByRole("button", { name: "Done", exact: true }).click();
      assert.deepEqual(issued, [{ name: "CI runner", permissions: ["discover","run"] }, { name: "Fleet manager", permissions: ["discover","manage-fleet"] }]);
    } finally {
      await page.unroute("**/console/api/fleet/keys", keyRoute);
      await page.unroute("**/console/api/fleet/keys/issue", keyRoute);
    }
    assert.deepEqual(errors, []);
  } finally {
    await unroute();
    await context.close();
  }
}

// The operator also controls the gateway-wide minimum from the same panel.
// Pausing it never lifts a fleet's own active lock.
async function assertOperatorLockFixtures(browser) {
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
  const page = await context.newPage();
  const server = lockServer(
    lockFixture({ enabled: true, globalEnabled: true, revision: 2, keys: [{ id: "superuser", name: "Gateway admin key", role: "superuser" }] }),
    { enabled: true, revision: 3 },
  );
  const unroute = await routeLock(page, server);
  try {
    await login(page, "admin");
    await pageLink(page, "keys");
    const operatorKey = page.locator("tr").filter({hasText: "Gateway admin key"});
    await operatorKey.getByText("superuser", {exact: true}).waitFor();
    assert.equal(await operatorKey.getByRole("button").count(), 0);
    await pageLink(page, "lock");
    await page.locator("#lock-enforcement").filter({ hasText: /^Locked$/ }).waitFor();
    assert.match(await lockSummary(page), /Enforced by the gateway minimum and this fleet's lock/);
    assert.equal(await page.locator(".lock-summary .lock-actions").count(), 0, "Two switches keep their actions in labelled rows");
    for (const width of [1440, 390]) {
      await page.setViewportSize({ width, height: 900 });
      assert.ok(await page.locator("#app").evaluate((element) => element.scrollWidth <= element.clientWidth), `Lock switches overflow at ${width}px`);
      if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
        await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, `access-lock-operator-${width}.png`), fullPage: true });
    }
    await page.setViewportSize({ width: 1440, height: 1000 });
    await page.locator('[data-action="lock-pause"][data-id="global"]').click();
    await page.getByText("Fleets that enabled their own lock stay locked.", { exact: false }).waitFor();
    await page.locator("#modal-form select[name=pause]").selectOption("900");
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1), { method: "PUT", path: "/console/api/admin/vault", body: { revision: 3, enabled: true, pauseSeconds: 900 } });
    await until(async () => /Enforced by this fleet's lock\. The gateway minimum is paused until .*\(in 1\dm\)\.$/.test(await lockSummary(page)), "Operator pause bypassed the fleet lock");
    assert.match(await lockSummary(page), /^Locked New work /);
    const globalRow = page.locator('[data-lock-scope="global"]');
    await globalRow.getByText("Paused", { exact: true }).waitFor();
    await globalRow.locator('[data-action="lock-enable"]').filter({ hasText: "Lock all fleets" }).waitFor();
    await globalRow.locator('[data-action="lock-disable"]').click();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1).body, { revision: 4, enabled: false });
    await globalRow.getByText("Off", { exact: true }).waitFor();
    assert.deepEqual(await page.locator('[data-lock-scope="fleet"] button').allTextContents(), ["Pause fleet lock", "Turn off fleet lock"], "Each button must say which lock it changes");
    await globalRow.locator('[data-action="lock-enable"]').filter({ hasText: "Lock all fleets" }).click();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    assert.deepEqual(server.writes.at(-1).body, { revision: 5, enabled: true });

    // A failed operator read keeps the fleet view and withholds its controls.
    server.failGlobal = "Operator lock unavailable";
    await refreshPage(page);
    await until(async () => /Gateway lock settings could not be read: Operator lock unavailable\. Showing the gateway minimum as reported for this fleet\./.test(await lockSummary(page)), "Operator read failure was not shown");
    assert.equal(await page.locator('[data-id="global"]').count(), 0);
    assert.equal(await page.locator(".lock-scopes").count(), 0, "A failed operator read leaves no read-only operator row");
    await page.locator('.lock-summary [data-action="lock-pause"][data-id="fleet"]').waitFor();
    assert.equal(await page.locator("#stale-banner").isHidden(), true, "An operator read failure must not mark the fleet view stale");
  } finally {
    await unroute();
    await context.close();
  }
}

// Page chrome and the Access keys inventory keep their geometry. The header,
// navigation, page heading, and content edges match across Overview, Access
// keys, and Accounts whatever each page's height. A key's first use replaces
// "No record" in Last used, and revoking it, without moving any cell.
// Enable native scrollbars so a gutter change would show as a width change.
async function assertPageBoundsAndLastUsed() {
  const scrolling = await chromium.launch({
    headless: true,
    ignoreDefaultArgs: ["--hide-scrollbars"],
    ...(process.env.CONTROL_CONSOLE_TEST_CHROME
      ? { executablePath: process.env.CONTROL_CONSOLE_TEST_CHROME }
      : {}),
  });
  const context = await scrolling.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: "dark", reducedMotion: "reduce" });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const createdAt = "2026-01-02T03:04:05Z";
  // Every key starts active and unused, so the first use and the first
  // revocation each introduce the widest value their column has shown.
  const keys = [
    { id: "superuser", name: "Gateway admin key", role: "superuser", permissions: ["discover", "enroll", "run", "manage-fleet", "manage-gateway"], createdAt, gatewayConfigured: true },
    { id: "f".repeat(32), name: "First use fixture", role: "orchestrator", permissions: ["discover", "run"], createdAt },
    { id: "e".repeat(48), name: "L".repeat(96), role: "discovery", permissions: ["discover"], createdAt },
  ];
  const keyRoute = (route) => route.request().method() === "GET" ? route.fulfill({ json: keys }) : route.fallback();
  await page.route("**/console/api/fleet/keys", keyRoute);
  /** Visit a page by address so narrow layouts need no navigation overflow menu. */
  const visit = async (hash, title) => {
    await page.evaluate((target) => { location.hash = target; }, hash);
    await page.waitForFunction((expected) => document.querySelector("#page-title").textContent === expected && document.querySelector("#page-content").getAttribute("aria-busy") === "false", title);
  };
  const chrome = () => page.evaluate(() => {
    const box = (selector) => {
      const element = document.querySelector(selector);
      if (!element || !element.getClientRects().length) return null;
      const r = element.getBoundingClientRect();
      return [r.x, r.y, r.width, r.height].map(Math.round);
    };
    // Titles differ in length and pages in height, so those extents are not compared.
    const title = box("#page-title"), content = box("#page-content");
    const scroller = document.querySelector(".content-scroll");
    return {
      header: box(".console-header"), topbar: box(".topbar"), brand: box(".console-header .brand"), nav: box("nav"),
      account: box("#account-button"), heading: box(".page-heading"), title: title && [title[0], title[1], title[3]],
      content: content && [content[0], content[1], content[2]], scrollerWidth: scroller.clientWidth,
      overflow: document.documentElement.scrollWidth - innerWidth,
    };
  });
  const keyGeometry = () => page.evaluate(() => {
    const box = (element) => { const r = element.getBoundingClientRect(); return [r.x, r.y, r.width, r.height].map(Math.round); };
    const table = document.querySelector(".keys-table");
    return {
      headers: [...table.querySelectorAll("th")].map(box),
      cells: [...table.querySelectorAll("tbody tr")].map((row) => [box(row), ...[...row.cells].map(box)]),
      overflow: [table.parentElement.scrollWidth - table.parentElement.clientWidth, document.documentElement.scrollWidth - innerWidth],
    };
  });
  try {
    await login(page, "admin");
    // The operator sees all nine links. A native gutter used to push the
    // collapsed icons left and cover the phone menu's rounded corners.
    await page.setViewportSize({ width: 1280, height: 530 });
    await page.locator("#collapse-nav").click();
    const navigation = page.locator("#navigation");
    assert.ok(await navigation.evaluate((nav) => nav.scrollHeight <= nav.clientHeight),
      "The full rail should fit a short desktop window");
    for (const width of [1280, 390]) {
      await page.setViewportSize({ width, height: 400 });
      if (width === 390) await page.locator("#nav-toggle").click();
      const layout = await navigation.evaluate((nav) => ({
        overflow: nav.scrollHeight > nav.clientHeight,
        gutter: nav.offsetWidth - nav.clientWidth,
        centered: [...nav.querySelectorAll("a")].every((link) => {
          const icon = link.querySelector("svg").getBoundingClientRect();
          return Math.abs(icon.x + icon.width / 2 - nav.getBoundingClientRect().x - nav.offsetWidth / 2) < 1;
        }),
      }));
      assert.ok(layout.overflow, "The fixture needs scrolling navigation");
      assert.equal(layout.gutter, 0, `Navigation gutter at ${width}px`);
      if (width === 1280) assert.ok(layout.centered, "Rail icons must stay centered");
      await navigation.locator('a[href="#updates"]').focus();
      assert.ok(await navigation.evaluate((nav) => nav.scrollTop > 0), "Focus must reveal the last link");
      if (width === 390) await page.keyboard.press("Escape");
    }
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.locator("#collapse-nav").click();
    const pages = [["overview", "Fleet overview"], ["keys", "Access keys"], ["users", "Accounts"]];
    for (const width of [1440, 1024, 390]) {
      await page.setViewportSize({ width, height: 900 });
      let reference;
      for (const [hash, title] of pages) {
        await visit(hash, title);
        const bounds = await chrome();
        assert.equal(bounds.overflow, 0, `${title} scrolls sideways at ${width}px`);
        reference ??= { page: title, bounds };
        assert.deepEqual(bounds, reference.bounds, `${title} chrome moved from ${reference.page} at ${width}px`);
      }
    }

    await page.setViewportSize({ width: 1440, height: 900 });
    await visit("keys", "Access keys");
    const table = page.locator(".keys-table");
    await table.locator("tbody tr").first().waitFor();
    const scroller = page.locator(".content-scroll");
    const thumb = scroller.locator(".scroll-thumb");
    await thumb.waitFor({ state: "hidden" });
    const fullWidth = await scroller.evaluate((el) => el.clientWidth);
    await page.setViewportSize({ width: 1440, height: 300 });
    await thumb.waitFor();
    assert.equal(await scroller.evaluate((el) => el.clientWidth), fullWidth, "Showing the thumb must preserve page width");
    const handle = await thumb.boundingBox();
    assert.ok(handle && handle.x + handle.width === 1440 && handle.width <= 16,
      "The thumb should fit in the right page margin");
    await page.mouse.move(handle.x + handle.width / 2, handle.y + 10);
    await page.mouse.down();
    await page.mouse.move(handle.x - 40, 298, { steps: 4 });
    await page.mouse.up();
    assert.ok(await scroller.evaluate((el) => el.scrollTop > 0 && el.scrollTop + el.clientHeight >= el.scrollHeight - 1),
      "Dragging outside the track should reach the end of the page");
    await page.setViewportSize({ width: 1440, height: 900 });
    await thumb.waitFor({ state: "hidden" });
    assert.deepEqual((await table.locator("th").allInnerTexts()).slice(0, 6), ["Name", "Permissions", "Status", "Last used", "Created", "Key ID"]);
    const firstUse = table.locator("tr").filter({ hasText: "First use fixture" });
    const lastUsed = firstUse.locator('td[data-label="Last used"]');
    assert.equal(await lastUsed.innerText(), "No record");
    const operator = table.locator("tr").filter({ hasText: "Gateway admin key" });
    assert.equal(await operator.locator('td[data-label="Last used"]').innerText(), "No record");
    assert.equal(await operator.getByRole("button").count(), 0, "Gateway-configured keys have no menu");
    for (const width of [1440, 1024, 768, 390]) {
      await page.setViewportSize({ width, height: 900 });
      delete keys[1].lastUsed;
      delete keys[1].revoked;
      await refreshPage(page);
      await until(async () => (await lastUsed.innerText()) === "No record", "Last used fixture did not reset");
      const before = await keyGeometry();
      assert.deepEqual(before.overflow, [0, 0], `Access keys overflow at ${width}px`);
      assert.equal(await firstUse.locator('td[data-label="Key ID"]').innerText(), keys[1].id, "Key IDs stay complete");
      keys[1].lastUsed = new Date().toISOString();
      await refreshPage(page);
      await until(async () => (await lastUsed.innerText()) !== "No record", "First use was not shown");
      assert.deepEqual(await keyGeometry(), before, `First use moved the Access keys layout at ${width}px`);
      keys[1].revoked = true;
      await refreshPage(page);
      await firstUse.getByText("Revoked", { exact: true }).waitFor();
      assert.deepEqual(await keyGeometry(), before, `Revoking moved the Access keys layout at ${width}px`);
    }
    assert.deepEqual(errors, []);
  } finally {
    await page.unroute("**/console/api/fleet/keys", keyRoute);
    await context.close();
    await scrolling.close();
  }
}

// The real gateway: lock the fixture fleet, allow an orchestrator key on one
// worker, revoke it, and unlock again so later bearer requests still work.
async function assertAccessLockGateway(page) {
  await pageLink(page, "keys");
  const accountRow = page.locator("tr").filter({hasText: "Fleet account key"});
  const accountId = await accountRow.locator("td.mono").innerText();
  assert.equal(await page.getByText("Gateway admin key", {exact: true}).count(), 0);
  await page.getByRole("button", { name: "Create key", exact: false }).click();
  await page.locator("#modal-form input[name=name]").fill("Lock orchestrator");
  assert.ok(await page.getByLabel("Enroll machines", {exact:true}).isChecked());
  assert.ok(await page.getByLabel("Run work", {exact:true}).isChecked());
  await submitModal(page);
  await page.locator("#secret-value").waitFor();
  await page.getByRole("button", { name: "Done", exact: true }).click();
  const orchestratorRow = page.locator("tr").filter({ hasText: "Lock orchestrator" });
  await orchestratorRow.getByText("Enroll machines, Run work", { exact: true }).waitFor();
  const orchestratorId = await orchestratorRow.locator("td.mono").innerText();
  const eligibleIds = await page.locator("tbody tr").filter({hasText: "Active"}).filter({hasText: "run work"}).locator("td.mono").allTextContents();
  await pageLink(page, "lock");
  await page.locator("#lock-enforcement").filter({ hasText: /^Unlocked$/ }).waitFor();
  try {
    await page.locator('[data-action="lock-enable"][data-id="fleet"]').click();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    await page.locator("#lock-enforcement").filter({ hasText: /^Locked$/ }).waitFor();
    assert.equal(await lockSummary(page), "Locked New work on this fleet's workers is refused: no allowance is active. Enforced by this fleet's lock.");
    await page.locator('.panel-heading [data-action="allowance-add"]').click();
    const select = page.locator("#modal-form select[name=keyId]");
    const options = select.locator('option:not([value=""])');
    assert.deepEqual((await options.evaluateAll((opts) => opts.map((o) => o.value))).sort(), eligibleIds.sort());
    assert.match(await select.locator(`option[value="${accountId}"]`).textContent(), /Fleet account key/);
    await select.selectOption(orchestratorId);
    await page.locator("#modal-form select[name=scope]").selectOption("selected");
    await page.locator("#allowance-machines label").filter({ hasText: "renamed-worker" }).locator("input").check();
    await page.locator("#modal-form select[name=expiry]").selectOption("3600");
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    const row = page.locator(".lock-allowances tr[data-allowance]").filter({ hasText: "Lock orchestrator" });
    await row.getByText("renamed-worker", { exact: true }).waitFor();
    assert.match(await row.innerText(), /in (59m|1h 0m)/);
    await row.locator('[data-action="allowance-revoke"]').click();
    await submitModal(page);
    await page.locator("#dialog").waitFor({ state: "hidden" });
    await page.locator(`tr[data-refused="${orchestratorId}"]`).filter({ hasText: "Nothing while locked" }).waitFor();
  } finally {
    if (await page.locator('[data-action="lock-disable"][data-id="fleet"]').count()) {
      await page.locator('[data-action="lock-disable"][data-id="fleet"]').click();
      await submitModal(page);
      await page.locator("#dialog").waitFor({ state: "hidden" });
    }
  }
  await page.locator("#lock-enforcement").filter({ hasText: /^Unlocked$/ }).waitFor();
  await pageLink(page, "activity");
  await page.locator("#audit-category").selectOption("vault");
  // Enabling may be audited as vault.enable or vault.lock; both are labelled.
  for (const label of [/Enabled fleet lock|Locked fleet/, "Added lock allowance", "Revoked lock allowance", "Disabled fleet lock"])
    await page.locator("tbody tr").filter({ hasText: label }).first().waitFor();
  assert.equal(await page.locator("tbody tr").filter({ hasText: /vault\./ }).count(), 0, "Vault audit actions must be labelled");
  await page.locator("#audit-category").selectOption("");
}
async function keyAction(page, row, action) {
  const trigger = row.getByRole("button", {name: /^Actions for /});
  const name = await trigger.getAttribute("aria-label");
  await trigger.click();
  await page.getByRole("menu", {name, exact:true}).getByRole("menuitem", {name: action, exact:true}).click();
}

async function pageLink(page, hash) {
  if (await page.locator("#nav-toggle").isVisible()) await page.locator("#nav-toggle").click();
  await page.locator(`nav a[href="#${hash}"]`).click();
  await page.waitForFunction(
    (expected) =>
      document.querySelector("#page-title").textContent === expected,
    {
      machines: "Machines",
      keys: "Access keys",
      lock: "Access lock",
      activity: "Activity",
      events: "Events",
      invitations: "Invitations",
      users: "Accounts",
      updates: "Updates",
    }[hash],
  );
}

async function refreshPage(page) {
  await page.evaluate(async () => {
    const { state } = await import("/console/static/state.js");
    const { refresh } = await import("/console/static/console.js");
    // Wait and request in the same browser turn so the polling timer cannot
    // start between a separate idle check and a manual refresh.
    const deadline = Date.now() + 10000;
    while (state.busy) {
      if (Date.now() >= deadline) throw new Error("Console refresh did not finish");
      await new Promise((resolve) => setTimeout(resolve, 10));
    }
    await refresh(true);
  });
}

async function assertAuxiliaryRefreshTimestamp(page, snapshot) {
  const statusURL = "**/console/api/status";
  const keysURL = "**/console/api/fleet/keys";
  const first = "2026-01-01T12:34:56Z";
  const second = "2026-01-01T12:40:00Z";
  let observedAt = first;
  const status = (route) => route.fulfill({ json: { ...snapshot, observedAt } });
  const unavailable = (route) => route.fulfill({ status: 503, body: "Keys unavailable." });
  const banner = page.locator("#stale-banner");
  await page.route(statusURL, status);
  try {
    await pageLink(page, "keys");
    await refreshPage(page);
    const clock = async (time) => (await import("/console/static/ui.js")).clock(time);
    const initialTime = await page.evaluate(clock, first);
    const previousContent = await page.locator("#page-content").innerText();
    assert.doesNotMatch(previousContent, /Fetching current records/);

    observedAt = second;
    await page.route(keysURL, unavailable);
    await refreshPage(page);
    assert.equal(await banner.textContent(), `Keys unavailable. Last update ${initialTime}.`);
    assert.equal(await page.locator("#page-content").innerText(), previousContent);
    await page.unroute(keysURL, unavailable);

    await refreshPage(page);
    assert.equal(await banner.isHidden(), true, "Successful refresh clears the warning");
    await page.route(keysURL, unavailable);
    await refreshPage(page);
    const refreshedTime = await page.evaluate(clock, second);
    assert.equal(await banner.textContent(), `Keys unavailable. Last update ${refreshedTime}.`);
  } finally {
    await page.unroute(keysURL, unavailable);
    await page.unroute(statusURL, status);
    await page.locator('.brand[href="#overview"]').click();
    await refreshPage(page);
  }
}

async function assertAccountRefreshRecovery(page) {
  const statusURL = "**/console/api/status";
  const unavailable = (route) => route.abort();
  const banner = page.locator("#stale-banner");
  const confirmation = page.locator("#account-form input[name=confirm]");
  await confirmation.focus();
  const input = await confirmation.elementHandle();
  const value = await confirmation.inputValue();
  await page.route(statusURL, unavailable);
  try {
    await refreshPage(page);
    assert.equal(await banner.isVisible(), true, "A network failure shows the warning");
  } finally {
    await page.unroute(statusURL, unavailable);
  }
  await refreshPage(page);
  assert.equal(await banner.isHidden(), true, "Account refresh clears the warning after recovery");
  assert.equal(await confirmation.inputValue(), value, "Refresh preserves the pending password");
  assert.equal(await input.evaluate((field) => field === document.activeElement), true, "Refresh preserves the original focused input");
}

async function assertBackgrounds(page) {
  const image = () => page.locator(".content-scroll").evaluate((el) => getComputedStyle(el).backgroundImage);
  const canvas = () => page.locator("#app").evaluate((el) => getComputedStyle(el).backgroundImage);
  const theme = (scope, name) => page.locator(scope).getByRole("group", { name: "Theme" }).getByRole("button", { name });
  const choose = (scope, id) => page.locator(`${scope} [data-action=background][data-id=${id}]`).click();
  const selected = (scope) => page.locator(`${scope} [data-action=background][aria-pressed=true]`).getAttribute("data-id");
  const input = page.locator("#account-form input[name=confirm]");
  await input.fill("unfinished");
  assert.equal(await selected("#content"), "plain");
  assert.equal(await image(), "none");
  assert.equal(await theme("#content", "Simple").getAttribute("aria-pressed"), "true");
  assert.equal(await canvas(), "none");
  await theme("#content", "Prism").click();
  const lightPrism = await canvas();
  assert.match(lightPrism, /linear-gradient/);
  await choose("#content", "drift");
  const drift = await image();
  assert.ok(drift.includes("data:image/svg+xml"));
  await page.locator("#account-button").click();
  assert.equal(await theme("#account-menu", "Prism").getAttribute("aria-pressed"), "true");
  assert.equal(await selected("#account-menu"), "drift");
  await page.locator('[data-theme-choice="dark"]').click();
  assert.notEqual(await canvas(), lightPrism, "Prism follows the selected color mode");
  assert.match(await canvas(), /linear-gradient/);
  assert.notEqual(await image(), drift, "The artwork follows the color theme");
  await choose("#account-menu", "keycaps");
  assert.equal(await selected("#content"), "keycaps");
  await page.locator('[data-theme-choice="light"]').click();
  await theme("#account-menu", "Simple").click();
  assert.equal(await canvas(), "none");
  assert.equal(await theme("#content", "Simple").getAttribute("aria-pressed"), "true");
  assert.equal(await selected("#account-menu"), "keycaps", "Switching themes preserves artwork");
  await page.keyboard.press("Escape");
  assert.equal(await input.inputValue(), "unfinished");
  const keycaps = await image();
  assert.ok(keycaps.includes("data:image/svg+xml") && keycaps !== drift);
  await pageLink(page, "machines");
  assert.equal(await image(), keycaps, "Key positions and legends stay fixed across pages");
  await page.locator("#account-button").click();
  await page.locator('#account-menu a[href="#account"]').click();
  await page.locator("#account-form").waitFor();
  assert.equal(await selected("#content"), "keycaps");
  await choose("#content", "plain");
  assert.equal(await image(), "none");
  await theme("#content", "Prism").click();
  assert.equal(await canvas(), lightPrism);
  await choose("#content", "relay");
  const relay = await image();
  assert.ok(relay.includes("data:image/svg+xml") && relay !== keycaps);
  await page.reload();
  await page.locator("#account-form").waitFor();
  assert.equal(await theme("#content", "Prism").getAttribute("aria-pressed"), "true");
  assert.equal(await canvas(), lightPrism, "Reload restores Prism");
  assert.equal(await selected("#content"), "relay");
  assert.equal(await image(), relay, "Reload restores the same composition");
  await pageLink(page, "machines");
  assert.equal(await image(), relay, "Navigation keeps the selected scene");
  await refreshPage(page);
  assert.equal(await image(), relay, "Data refresh keeps the artwork in place");
  await page.locator("#account-button").click();
  await page.locator('#account-menu a[href="#account"]').click();
  await page.locator("#account-form").waitFor();
  assert.equal(await image(), relay);
}

async function assertProfilePicture(page) {
  // Exercise every possible byte without relying on a random sample.
  const mix = await page.evaluate(async () => {
    const { randomPeople, personImage } = await import("/console/static/avatar-people.js");
    const earrings = { "waves and beard": 0, "bald": 0, "side part and mustache": 0, "high bun": 0, "headscarf": 0 };
    let previous = [], turbans = 0;
    for (let byte = 0; byte < 256; byte++) {
      const grid = randomPeople(() => byte.toString(16).padStart(2, "0").repeat(8), previous);
      previous = [...grid.values()];
      if (grid.has("turban")) turbans++;
      for (const name of Object.keys(earrings)) {
        if (personImage(grid.get(name)).includes("#ffd54d")) earrings[name]++;
      }
    }
    return { turbans, earrings };
  });
  assert.equal(mix.turbans, 64);
  assert.deepEqual(mix.earrings, { "waves and beard": 7, "bald": 7, "side part and mustache": 7, "high bun": 96, "headscarf": 0 });

  const typed = page.locator("#account-form input[name=confirm]");
  const profile = page.locator("#avatar");
  const current = page.locator(".avatar-current");
  const choices = page.locator(".avatar-choices:not([hidden])");
  const chosen = choices.locator('[aria-pressed="true"]');
  const people = page.getByRole("button", { name: "People", exact: true });
  const animals = page.getByRole("button", { name: "Animals", exact: true });
  const shuffle = page.getByRole("button", { name: "Shuffle", exact: true });
  const initial = page.getByRole("button", { name: "Initial", exact: true });
  const checkGrid = async (pattern) => {
    assert.equal(await choices.locator("svg").count(), 28);
    const buttons = await choices.locator("button").evaluateAll((items) =>
      items.map(button => ({
        name: button.getAttribute("aria-label"), seed: button.dataset.id,
        top: button.offsetTop, image: button.innerHTML,
      })));
    const rows = new Set(buttons.map(button => button.top));
    assert.equal(rows.size, 4);
    for (const top of rows) {
      const row = buttons.filter(button => button.top === top);
      assert.equal(row.length, 7);
      if (row[0].seed.startsWith("p2:")) assert.equal(row.filter(button => "567".includes(button.seed[5])).length, 1);
    }
    assert.equal(new Set(buttons.map(button => button.name)).size, 28);
    assert.equal(new Set(buttons.map(button => button.image)).size, 28);
    for (const {name, seed} of buttons) {
      assert.match(name, /^[A-Z][a-z]+( [a-z]+)*( 2)?$/);
      assert.match(seed, pattern);
    }
    return buttons;
  };
  await typed.fill("typed before choosing");
  assert.equal(await profile.textContent(), "B");
  assert.equal(await people.getAttribute("aria-pressed"), "true");
  assert.equal(await initial.getAttribute("aria-pressed"), "true");
  const portrait = /^p2:[0-9a-f]{16}$/;
  const originalPeople = await checkGrid(portrait);
  assert.ok(originalPeople.some(button => button.name === "Bald with beard"));
  const slot = name => name === "Turban" ? "Short waves" : name;
  await shuffle.click();
  const shuffled = await checkGrid(portrait);
  for (const button of shuffled) {
    const previous = originalPeople.find(item => slot(item.name) === slot(button.name));
    assert.notEqual(button.image, previous.image, `Shuffle repeated ${button.name}`);
    assert.notEqual(button.top, previous.top, `Shuffle left ${button.name} in the same row`);
    if (previous.name === button.name) assert.notEqual(button.seed[5], previous.seed[5], `Shuffle kept the skin tone for ${button.name}`);
  }
  const viewport = page.viewportSize();
  await page.setViewportSize({width: 320, height: 700});
  await checkGrid(portrait);
  assert.ok(await choices.evaluate(el => el.scrollWidth <= el.clientWidth));
  await page.setViewportSize(viewport);
  assert.equal(await profile.textContent(), "B", "Shuffling must not change the picture");

  const choice = page.getByRole("button", { name: "Bald", exact: true });
  const picture = await choice.innerHTML();
  await choice.click();
  await until(async () => (await chosen.getAttribute("aria-label")) === "Bald", "The chosen picture was not saved");
  assert.equal(await profile.innerHTML(), picture);
  assert.equal(await current.innerHTML(), picture);
  await animals.click();
  assert.equal(await animals.getAttribute("aria-pressed"), "true");
  const original = await choices.innerHTML();
  await shuffle.click();
  assert.notEqual(await choices.innerHTML(), original);
  await checkGrid(/^[0-9a-f]{16}$/);
  assert.equal(await chosen.count(), 0);
  await people.click();
  assert.equal(await chosen.innerHTML(), picture, "Switching back should keep the previous choices");
  await shuffle.click();
  assert.equal(await profile.innerHTML(), picture, "Shuffling must keep the saved picture");
  assert.equal(await typed.inputValue(), "typed before choosing", "Choosing a picture must keep the password form");

  // A refused change keeps the saved picture. Another browser draws the same one.
  const refuse = (route) => route.fulfill({ status: 500, body: "Picture unavailable" });
  await page.route("**/console/api/session/avatar", refuse);
  await initial.click();
  await page.locator("#toast").filter({ hasText: "Picture unavailable" }).waitFor();
  assert.equal(await profile.innerHTML(), picture);
  await page.unroute("**/console/api/session/avatar", refuse);
  const other = await page.context().browser().newContext();
  try {
    const second = await other.newPage();
    await login(second, "browser-owner");
    assert.equal(await second.locator("#avatar").innerHTML(), picture);
  } finally {
    await other.close();
  }

  await animals.click();
  const animal = choices.locator("button").nth(1);
  const animalPicture = await animal.innerHTML();
  await animal.click();
  await until(async () => (await profile.innerHTML()) === animalPicture, "The original character was not saved");
  await people.click();
  assert.equal(await current.innerHTML(), animalPicture);
  await initial.click();
  await until(async () => (await profile.textContent()) === "B", "The initial was not restored");
  await typed.fill("");
}

// The operator watches the Accounts page while an administrator changes their
// own picture in another browser.
async function assertAccountPictures(page, admin) {
  const avatar = (view) => view.locator("tbody tr").filter({ has: view.getByText("browser-owner", { exact: true }) }).locator(".avatar");
  const size = async () => {
    const box = await avatar(page).boundingBox();
    return [box.width, box.height];
  };
  const openAccount = async () => {
    await admin.locator("#account-button").click();
    await admin.locator('#account-menu a[href="#account"]').click();
    await admin.locator("#avatar-settings").waitFor();
  };
  // The fallback comes from the listed account, not from who is signed in.
  assert.equal(await page.locator("#avatar").textContent(), "A");
  assert.equal(await avatar(page).textContent(), "B");
  assert.equal(await avatar(page).locator("svg").count(), 0);
  assert.equal(await avatar(page).getAttribute("aria-hidden"), "true", "The name beside it already identifies the account");
  assert.deepEqual(await size(), [32, 32]);

  await openAccount();
  const choice = admin.locator(".avatar-choices button").nth(5);
  const picture = await choice.innerHTML();
  await choice.click();
  await until(async () => (await admin.locator("#avatar").innerHTML()) === picture, "The picture was not saved");
  await refreshPage(page);
  assert.equal(await avatar(page).innerHTML(), picture, "Accounts must draw the picture the account chose");
  assert.deepEqual(await size(), [32, 32]);
  assert.equal(await page.locator("#avatar").textContent(), "A", "Another account's picture must not replace your own");
  await pageLink(admin, "users");
  await avatar(admin).waitFor();
  assert.equal(await avatar(admin).innerHTML(), picture, "Your own row must match the sidebar");

  await openAccount();
  await admin.getByRole("button", { name: "Initial", exact: true }).click();
  await until(async () => (await admin.locator("#avatar").textContent()) === "B", "The initial was not restored");
  await refreshPage(page);
  assert.equal(await avatar(page).textContent(), "B");
  assert.equal(await avatar(page).locator("svg").count(), 0);
}

async function assertOverviewFullFleet(page, snapshot) {
  const online = Array.from({ length: 12 }, (_, i) => ({
    ...snapshot.nodes[0],
    id: `full-fleet-${i}`,
    name: `online-host-${String(i + 1).padStart(2, "0")}`,
    online: true,
    disabled: false,
    status: "summary",
    runAs: "user",
    hybridId: i === 11 ? "full-fleet-pair" : undefined,
    hybridRole: i === 11 ? "user" : undefined,
  }));
  const nodes = [
    ...online,
    { ...online[11], id: "full-fleet-system", name: "paired-system", hybridRole: "system", runAs: "system" },
    { ...online[0], id: "full-fleet-offline", name: "offline-host", online: false, status: "offline" },
    { ...online[0], id: "full-fleet-disabled", name: "disabled-host", disabled: true },
  ];
  await page.route("**/console/api/status", (route) => route.fulfill({ json: { ...snapshot, nodes } }));
  try {
    await pageLink(page, "machines");
    await refreshPage(page);
    await page.locator("#machine-search").fill("no-matches");
    await page.locator('[data-action="filter-state"][data-filter="offline"]').click();
    await page.locator('.brand[href="#overview"]').click();
    await page.getByRole("button", { name: "online-host-12", exact: true }).waitFor();
    const names = page.locator(".machine-table .machine-name");
    const expected = online.map((node) => node.name);
    assert.deepEqual((await names.allTextContents()).sort(), expected, "Overview must show every online enabled host, even beyond eight and after Machines filters");
    assert.equal(await page.locator("#nav-count").textContent(), "14", "Hybrid contexts must count as one host");
    await page.locator('[data-action="sort"][data-sort="name"]').click();
    assert.deepEqual((await names.allTextContents()).sort(), expected, "Sorting must not hide hosts");
    await page.setViewportSize({ width: 390, height: 844 });
    await page.getByRole("button", { name: "online-host-12", exact: true }).scrollIntoViewIfNeeded();
    assert.equal(await names.count(), 12, "Narrow layouts must retain every online enabled host");
    await page.locator('.panel-heading [data-action="filter-machines"][data-filter="all"]').click();
    await page.locator("#machine-search").waitFor();
    assert.equal(await page.locator("#machine-search").inputValue(), "");
    assert.equal(await names.count(), 14, "All machines must retain offline and disabled hosts without duplicating Hybrid contexts");
    assert.equal(await page.locator('[data-action="filter-state"][aria-pressed="true"]').getAttribute("data-filter"), "all");
    const picker = page.getByRole("combobox", {name: "Filter machines by state"});
    assert.equal(await picker.inputValue(), "all");
    await picker.selectOption("offline");
    await refreshPage(page);
    assert.equal(await picker.inputValue(), "offline");
    assert.deepEqual(await names.allTextContents(), ["offline-host"]);
    await picker.selectOption("all");
    await pageLink(page, "keys");
    assert.equal(await page.locator("#navigation").isVisible(), false, "Selecting a page closes the phone navigation");
  } finally {
    await page.setViewportSize({ width: 1440, height: 1000 });
    await page.unroute("**/console/api/status");
    await page.locator('.brand[href="#overview"]').click();
    await refreshPage(page);
  }
}

// Details always open over the page, which keeps its layout behind them.
async function assertDetailsDrawer(page, worker) {
  const drawer = page.locator("dialog.machine-drawer"),
    // One step, so that polling cannot replace the table before it is measured.
    table = () => page.evaluate(() => JSON.stringify(document.querySelector(".machine-table").getBoundingClientRect()));
  try {
    for (const width of [1920, 1440, 1024]) {
      await page.setViewportSize({ width, height: 1000 });
      const before = await table();
      await worker.click();
      await drawer.waitFor();
      assert.ok(await drawer.evaluate((element) => element.matches(":modal") && element.getBoundingClientRect().right === innerWidth), "Details must open over the right edge of the page");
      assert.equal(await table(), before, `Opening details must not resize the table at ${width}px`);
      await page.mouse.click(10, 100);
      assert.equal(await page.locator("#dialog").isVisible(), false, "A backdrop click closes the details drawer");
    }
  } finally {
    await page.setViewportSize({ width: 1440, height: 1000 });
  }
}

async function assertOverviewSummary(page, snapshot) {
  const base = { ...snapshot.nodes[0], online: true, disabled: false, status: "summary", activeCount: 0, leased: false, lastSeen: new Date().toISOString() },
    nodes = [
      { ...base, id: "summary-busy", name: "summary-busy", activeCount: 3, work: { tasks: 2 }, tunnels: { forward: 0, reverse: 1 } },
      { ...base, id: "summary-reserved", name: "summary-reserved", leased: true, leaseExpires: new Date(Date.now() + 3600000).toISOString(), tunnels: { forward: 0, reverse: 0 } },
      { ...base, id: "summary-silent", name: "summary-silent", status: "stale", activeCount: 7, tunnels: undefined },
      { ...base, id: "summary-offline", name: "summary-offline", online: false, status: "offline" },
    ];
  const statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes, observedAt: new Date().toISOString() } });
  await page.route("**/console/api/status", statusRoute);
  try {
    await refreshPage(page);
    const text = async (selector) => (await page.locator(selector).innerText()).replace(/\s+/g, " ").trim();
    assert.deepEqual(await page.locator("#page-content > *").evaluateAll((elements) => elements.map((element) => element.className)), ["overview-summary", "panel"], "Overview has its summary and the machine table");
    assert.equal(await text(".availability"), "Availability 3 online 1 offline");
    assert.equal(await text(".workload"), "Active operations 3 Across 1 machine", "Only machines with a health report count");
    assert.match(await text(".gateway-card"), /^Gateway .*CPU .*Memory .*State disk /);
    const [fleet, gateway] = await page.locator(".overview-summary > section").evaluateAll((elements) => elements.map((element) => {
      const { top, right, left, bottom } = element.getBoundingClientRect();
      return { top, right, left, bottom };
    }));
    assert.ok(fleet.right === gateway.left && fleet.top === gateway.top && fleet.bottom === gateway.bottom, "Fleet and gateway share a divider in one summary");
    assert.match(await text("#freshness"), /^Updated \d+s ago$/, "Even a fresh snapshot shows its age");
    assert.deepEqual(await page.locator(".availability-bar > span").evaluateAll((bars) => bars.map((bar) => bar.className)),
      ["online", "online", "online", "offline"]);
    assert.equal(await text('tr[data-id="summary-busy"] .status-column small'), "2 tasks, 1 tunnel");
    const tunnelSort = page.getByRole("button", { name: "Tunnels", exact: true });
    for (const direction of ["descending", "ascending"]) {
      await tunnelSort.click();
      assert.equal(await tunnelSort.locator("..").getAttribute("aria-sort"), direction);
      assert.deepEqual(await page.locator(".machine-table .machine-name").allTextContents(),
        direction === "descending" ? ["summary-busy", "summary-reserved", "summary-silent"] : ["summary-reserved", "summary-busy", "summary-silent"],
        "Unreported tunnel counts must sort after zero in both directions");
    }
    await page.locator('[data-sort="name"]').click();

    // The card and its filter count the same machines.
    await page.locator('.workload[data-filter="work"]').click();
    await page.locator('[data-action="filter-state"][data-filter="work"][aria-pressed="true"]').waitFor();
    const names = page.locator(".machine-table .machine-name");
    assert.deepEqual(await names.allTextContents(), ["summary-busy"]);
    await page.locator('[data-action="filter-state"][data-filter="reserved"]').click();
    assert.deepEqual(await names.allTextContents(), ["summary-reserved"]);
    nodes[1].leased = false;
    await page.locator('[data-action="filter-state"][data-filter="all"]').click();
    await refreshPage(page);
    assert.equal(await page.locator('.state-filter [data-filter="reserved"]').count(), 0, "Reserved appears only while a machine is reserved");
    await page.locator('.brand[href="#overview"]').click();
    await page.locator(".gateway-card").waitFor();
    const summary = page.locator(".fleet-summary");
    for (const width of [1440, 390, 375, 361, 320]) {
      await page.setViewportSize({ width, height: 844 });
      assert.ok(await page.locator("#freshness").isVisible());
      const before = await page.evaluate(() => document.querySelector(".fleet-summary").getBoundingClientRect().height);
      nodes[2].status = "update";
      await refreshPage(page);
      await summary.locator(".availability .summary-title").getByRole("link", { name: "1 updating" }).waitFor();
      // Read one render. Polling can replace the summary between locator calls.
      const { title, link, activity, height } = await page.evaluate(() => {
        const fleet = document.querySelector(".fleet-summary");
        const rect = (selector) => fleet.querySelector(selector).getBoundingClientRect().toJSON();
        return {
          title: rect(".availability .summary-title"),
          link: rect('[data-filter="updating"]'),
          activity: rect(".workload .summary-title"),
          height: fleet.getBoundingClientRect().height,
        };
      });
      assert.equal(link.right, title.right, `Updating must align right at ${width}px`);
      if (width > 360) {
        assert.equal(activity.y, title.y, `Fleet headings must start together at ${width}px`);
        assert.equal(activity.height, title.height, `Wrapped headings must share one row at ${width}px`);
      }
      assert.equal(height, before, `Updating must not resize the summary at ${width}px`);
      assert.ok(await page.evaluate(() => document.querySelector(".content-scroll").scrollWidth <= document.querySelector(".content-scroll").clientWidth), `Overview overflows at ${width}px`);
      nodes[2].status = "stale";
      await refreshPage(page);
    }
  } finally {
    await page.setViewportSize({ width: 1440, height: 1000 });
    await page.unroute("**/console/api/status", statusRoute);
    await page.locator('.brand[href="#overview"]').click();
    await refreshPage(page);
  }
}

async function assertCustomMachineOrder(page, snapshot) {
  const machineOrder = async () => (await import("/console/static/state.js")).state.machineOrder;
  await page.evaluate(async () => {
    const { state } = await import("/console/static/state.js");
    state.sort = "name";
    state.descending = false;
  });
  const baseNode = { ...snapshot.nodes[0], online: true, disabled: false, status: "summary" },
    alpha = { ...baseNode, id: "order-alpha", name: "alpha" },
    pair = { ...baseNode, id: "order-user", name: "beta-pair", hybridId: "order-pair", hybridRole: "user" },
    companion = { ...pair, id: "order-system", name: "beta-pair-system", hybridRole: "system" },
    offline = { ...baseNode, id: "order-offline", name: "offline", online: false, status: "offline" },
    disabled = { ...baseNode, id: "order-disabled", name: "disabled", disabled: true };
  let nodes = [offline, companion, alpha, disabled, pair];
  await page.route("**/console/api/status", (route) => route.fulfill({ json: { ...snapshot, nodes } }));
  const names = page.locator(".machine-table .machine-name"),
    dialog = page.locator("#dialog");
  const drag = async (name, target, after = false, cancel = false, duringDrag) => {
    const handle = page.getByRole("button", { name: "Reorder " + name, exact: true }),
      targetRow = page.locator(".machine-table tbody tr").filter({
        has: page.getByRole("button", { name: target, exact: true }),
      });
    await handle.scrollIntoViewIfNeeded();
    const start = await handle.boundingBox(),
      end = await targetRow.boundingBox(),
      source = await handle.locator("xpath=ancestor::tr").boundingBox(),
      keys = await page.locator(".machine-table tbody tr").evaluateAll((rows) =>
        rows.map((row) => row.dataset.orderKey)),
      sourceKey = await handle.getAttribute("data-order-key"),
      targetKey = await targetRow.getAttribute("data-order-key"),
      remaining = keys.filter((key) => key !== sourceKey),
      position = remaining.indexOf(targetKey) + Number(after) + 1;
    assert.ok(start && end);
    await page.mouse.move(start.x + start.width / 2, start.y + start.height / 2);
    await page.mouse.down();
    await page.mouse.move(start.x + start.width / 2, end.y + end.height * (after ? 0.8 : 0.2), { steps: 8 });
    assert.equal(await page.locator(".machine-drag-preview").count(), 1);
    const placeholder = page.locator(".machine-drop-placeholder"),
      gap = await placeholder.boundingBox(),
      shiftedTarget = await targetRow.boundingBox();
    assert.ok(gap && source && shiftedTarget, "Dragging must open a visible insertion slot");
    assert.ok(Math.abs(gap.height - source.height) < 2, "The gap must reserve the dragged row's full height");
    assert.ok(gap.width >= shiftedTarget.width - 2, "The drop slot must span the table width");
    assert.equal(await placeholder.getAttribute("data-position"), String(position));
    assert.equal(await placeholder.locator("strong").textContent(), "Drop " + name + " here");
    assert.equal(await placeholder.locator("small").textContent(), `Position ${position} of ${keys.length}`);
    assert.ok(Math.abs(after ? gap.y - shiftedTarget.y - shiftedTarget.height :
      gap.y + gap.height - shiftedTarget.y) < 2, "Rows must shift to show the exact landing position");
    await page.evaluate(() => new Promise((resolve) =>
      requestAnimationFrame(() => requestAnimationFrame(resolve))));
    assert.deepEqual(await placeholder.boundingBox(), gap, "The insertion slot must not oscillate under a stationary pointer");
    if (duringDrag) await duringDrag();
    if (cancel) await page.keyboard.press("Escape");
    await page.mouse.up();
    assert.equal(await page.locator(".machine-drag-preview").count(), 0);
    assert.equal(await placeholder.count(), 0, "Drop or cancellation must remove the insertion slot");
    assert.equal(await page.locator('.machine-table tr[style*="transform"]').count(), 0, "Temporary row shifts must be cleared");
    assert.equal(await dialog.isVisible(), false, "Dragging an icon must not open machine details");
    return gap;
  };
  try {
    await pageLink(page, "machines");
    await refreshPage(page);
    assert.equal(await page.getByRole("button", { name: "Custom order", exact: true }).count(), 0, "Direct dragging must not require an ordering dialog");
    assert.deepEqual(await names.allTextContents(), ["alpha", "beta-pair", "disabled", "offline"]);
    await page.getByRole("button", { name: "Reorder alpha", exact: true }).click();
    assert.equal(await dialog.isVisible(), false, "Clicking an icon must not open details or reorder");
    assert.equal(await page.evaluate(async () => localStorage.getItem((await import("/console/static/machines.js")).machineOrderStorageKey())), null);
    await drag("beta-pair", "alpha", false, true);
    assert.deepEqual(await names.allTextContents(), ["alpha", "beta-pair", "disabled", "offline"], "Escape must cancel without saving");
    const landing = await drag("beta-pair", "alpha", false, false, async () => {
      await refreshPage(page);
      assert.equal(await page.locator(".machine-dragging").count(), 1, "Polling must preserve the captured row");
      assert.deepEqual(await names.allTextContents(), ["alpha", "beta-pair", "disabled", "offline"], "Reordering must save only on drop");
      if (process.env.CONTROL_CONSOLE_SCREENSHOTS) {
        await mkdir(process.env.CONTROL_CONSOLE_SCREENSHOTS, { recursive: true });
        await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, "machine-drop-desktop.png") });
      }
    });
    assert.deepEqual(await names.allTextContents(), ["beta-pair", "alpha", "disabled", "offline"]);
    const landed = await page.locator(".machine-table tbody tr").first().boundingBox();
    assert.ok(Math.abs(landed.y - landing.y) < 2, "The committed row must land exactly in the previewed slot");
    await drag("beta-pair", "offline", true);
    assert.equal(await names.last().textContent(), "beta-pair", "Dropping after the last row must append");
    await drag("beta-pair", "alpha");
    const savedBeforeOutside = await page.evaluate(machineOrder);
    const outsideHandle = page.getByRole("button", { name: "Reorder beta-pair", exact: true }),
      outsideStart = await outsideHandle.boundingBox();
    await page.mouse.move(outsideStart.x + 10, outsideStart.y + 10);
    await page.mouse.down();
    await page.mouse.move(outsideStart.x + 10, 20, { steps: 8 });
    assert.equal(await page.locator(".machine-drop-placeholder").isVisible(), false, "Outside the list there must be no valid drop slot");
    await page.mouse.up();
    assert.deepEqual(await page.evaluate(machineOrder), savedBeforeOutside, "Dropping outside must not change the order");
    await page.mouse.move(outsideStart.x + 10, outsideStart.y + 10);
    await page.mouse.down();
    await page.mouse.move(outsideStart.x + 10, outsideStart.y + 90, { steps: 8 });
    await page.setViewportSize({ width: 1300, height: 950 });
    await waitForModule(page, async () => (await import("/console/static/machine-drag.js")).machineDrag === null);
    await page.mouse.up();
    assert.equal(await page.locator(".machine-drop-placeholder").count(), 0, "Resizing must cancel cached row geometry and clear the slot");
    assert.deepEqual(await page.evaluate(machineOrder), savedBeforeOutside);
    await page.setViewportSize({ width: 1440, height: 1000 });
    await selectContext(page, page.locator('.machine-table tr[data-id="order-user"]'), "System");
    assert.equal(await page.locator(".machine-table tbody tr").first().getAttribute("data-id"), "order-system", "Choosing a context must not move Hybrid hosts");
    await page.locator('.brand[href="#overview"]').click();
    await page.locator(".gateway-card").waitFor();
    assert.deepEqual(await names.allTextContents(), ["beta-pair", "alpha"], "Overview must use the same order without showing offline or disabled hosts");
    await page.locator('[data-action="sort"][data-sort="name"]').click();
    assert.deepEqual(await names.allTextContents(), ["alpha", "beta-pair"], "Column sorting must still work");
    await drag("beta-pair", "alpha");
    assert.deepEqual(await names.allTextContents(), ["beta-pair", "alpha"], "Dragging must replace the active column sort");

    // IDs, not display names or selected contexts, determine saved positions.
    nodes = [{ ...alpha, name: "aardvark-renamed" }, companion, pair,
      { ...baseNode, id: "order-new-z", name: "z-new" },
      { ...baseNode, id: "order-new-a", name: "a-new" }];
    await refreshPage(page);
    assert.deepEqual(await names.allTextContents(), ["beta-pair", "aardvark-renamed", "a-new", "z-new"], "Renames must retain positions, removed hosts must disappear and new hosts must append alphabetically");
    await page.reload();
    await page.getByRole("button", { name: "beta-pair", exact: true }).waitFor();
    assert.deepEqual(await names.allTextContents(), ["beta-pair", "aardvark-renamed", "a-new", "z-new"], "Reload must restore the saved order");
    await page.locator("#account-button").click();
    await page.locator('#account-menu [data-action="logout"]').click();
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#login").waitFor({ state: "visible" });
    assert.deepEqual(await page.evaluate(machineOrder), [], "Sign-out must clear the in-memory fleet preference");
    await login(page, "browser-owner");
    await page.getByRole("button", { name: "beta-pair", exact: true }).waitFor();
    assert.deepEqual(await names.allTextContents(), ["beta-pair", "aardvark-renamed", "a-new", "z-new"], "Sign-in must restore this fleet's saved order");

    const scoped = await page.evaluate(async () => {
      const { state } = await import("/console/static/state.js");
      const { machineOrderStorageKey, loadMachineOrder } = await import("/console/static/machines.js");
      const original = state.session,
        originalKey = machineOrderStorageKey(),
        saved = loadMachineOrder();
      try {
        state.session = { ...original, userId: "another-fleet" };
        const other = loadMachineOrder();
        state.session = { ...original, role: "superuser" };
        return { saved, other, operator: loadMachineOrder(), separateKey: originalKey !== machineOrderStorageKey() };
      } finally {
        state.session = original;
      }
    });
    assert.deepEqual(scoped.saved, ["hybrid:order-pair", "node:order-alpha", "node:order-disabled", "node:order-offline"]);
    assert.deepEqual(scoped.other, [], "Another fleet must not inherit an order");
    assert.deepEqual(scoped.operator, [], "Operator and account order must remain separate");
    assert.equal(scoped.separateKey, true);

    // A denied storage write must leave the prior order intact.
    await page.evaluate(() => {
      window.fixtureStorageSetItem = Storage.prototype.setItem;
      Storage.prototype.setItem = () => { throw new DOMException("Fixture storage denied", "SecurityError"); };
    });
    try {
      await drag("beta-pair", "aardvark-renamed", true);
      await page.getByText("Browser storage is unavailable. The machine order was not saved.", { exact: true }).waitFor();
      assert.equal(await names.first().textContent(), "beta-pair");
    } finally {
      await page.evaluate(() => {
        Storage.prototype.setItem = window.fixtureStorageSetItem;
        delete window.fixtureStorageSetItem;
      });
    }

    await page.getByRole("button", { name: "Reorder beta-pair", exact: true }).focus();
    await page.keyboard.press("Alt+ArrowDown");
    assert.deepEqual(await names.allTextContents(), ["aardvark-renamed", "beta-pair", "a-new", "z-new"]);
    assert.equal(await page.locator(":focus").getAttribute("aria-label"), "Reorder beta-pair", "Keyboard focus must follow the moved host");
    await refreshPage(page);
    assert.equal(await page.locator(":focus").getAttribute("aria-label"), "Reorder beta-pair", "Polling must retain focus on the correct handle");
    await page.keyboard.press("Alt+ArrowUp");
    assert.equal(await names.first().textContent(), "beta-pair");

    // On a filtered view, only visible slots move. Hidden hosts retain theirs.
    await pageLink(page, "machines");
    await page.locator("#machine-search").fill("new");
    await drag("z-new", "a-new");
    await page.locator("#machine-search").fill("");
    assert.deepEqual(await names.allTextContents(), ["beta-pair", "aardvark-renamed", "z-new", "a-new"]);
    await drag("a-new", "z-new");

    await page.setViewportSize({ width: 390, height: 844 });
    await drag("beta-pair", "aardvark-renamed", true, false, async () => {
      if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
        await page.screenshot({ path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, "machine-drop-mobile.png") });
    });
    assert.deepEqual(await names.allTextContents(), ["aardvark-renamed", "beta-pair", "a-new", "z-new"], "Icon dragging must also work in the stacked mobile layout");
    assert.ok(await page.locator("#app").evaluate((element) => element.scrollWidth <= element.clientWidth));
    const touch = await page.context().newCDPSession(page);
    try {
      const handle = page.getByRole("button", { name: "Reorder beta-pair", exact: true });
      await handle.scrollIntoViewIfNeeded();
      const start = await handle.boundingBox(),
        end = await page.locator(".machine-table tbody tr").first().boundingBox(),
        point = { x: start.x + start.width / 2, y: start.y + start.height / 2 };
      await touch.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [point] });
      await touch.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ x: point.x, y: end.y + 10 }] });
      await touch.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
      assert.deepEqual(await names.allTextContents(), ["beta-pair", "aardvark-renamed", "a-new", "z-new"], "Touch dragging must save on release");
      assert.equal(await dialog.isVisible(), false);
    } finally {
      await touch.detach();
    }

    await page.setViewportSize({ width: 1440, height: 1000 });
    const previousNodes = nodes;
    nodes = [...nodes, ...Array.from({ length: 24 }, (_, i) => ({
      ...baseNode, id: "order-scroll-" + i, name: "scroll-" + String(i).padStart(2, "0"),
    }))];
    await refreshPage(page);
    const scrollHandle = page.getByRole("button", { name: "Reorder beta-pair", exact: true });
    await scrollHandle.scrollIntoViewIfNeeded();
    const start = await scrollHandle.boundingBox(),
      scrollBox = await page.locator(".content-scroll").boundingBox(),
      beforeScroll = await page.locator(".content-scroll").evaluate((element) => element.scrollTop);
    await page.mouse.move(start.x + start.width / 2, start.y + start.height / 2);
    await page.mouse.down();
    await page.mouse.move(start.x + start.width / 2, scrollBox.y + scrollBox.height - 8, { steps: 8 });
    await page.waitForFunction((before) => document.querySelector(".content-scroll").scrollTop > before + 80, beforeScroll);
    await page.keyboard.press("Escape");
    await page.mouse.up();
    assert.equal(await page.locator(".machine-drag-preview").count(), 0, "Cancelling must stop the auto-scroll drag and remove its preview");
    const table = page.locator(".machine-table");
    for (const width of [1440, 768]) {
      await page.setViewportSize({ width, height: 800 });
      await page.locator(".content-scroll").evaluate((el) => { el.scrollTop = el.scrollHeight; });
      // The table changes its layout one frame after a resize. Until then the
      // header is already in place, but the narrow table cannot scroll yet.
      await page.waitForFunction((fits) => {
        const viewport = document.querySelector(".content-scroll").getBoundingClientRect();
        return document.querySelector(".machine-table").classList.contains("fits") === fits &&
          Math.abs(document.querySelector(".machine-table thead").getBoundingClientRect().top - viewport.top) < 1;
      }, width !== 768);
      const left = await table.evaluate((el) => {
        el.scrollLeft = el.scrollWidth;
        return el.scrollLeft;
      });
      assert.equal(left > 0, width === 768, "Only the narrower table should need horizontal scrolling");
      await table.focus();
      await page.evaluate(refreshConsole);
      await waitForModule(page, idle);
      assert.ok(await table.evaluate((el) => el === document.activeElement), "A refresh must not take the focus from the table");
      await refreshPage(page);
      const geometry = await table.evaluate((el) => {
        const viewport = el.closest(".content-scroll").getBoundingClientRect(),
          header = el.querySelector("thead").getBoundingClientRect(),
          disk = el.querySelector('[data-sort="disk"]').closest("th").getBoundingClientRect(),
          cell = el.querySelector(".disk-column").getBoundingClientRect();
        return {
          scrolled: el.getBoundingClientRect().top < viewport.top - header.height,
          top: header.top - viewport.top,
          aligned: Math.abs(disk.left - cell.left) < 1,
          visible: !!document.elementFromPoint(disk.left + 8, disk.top + 8)?.closest("thead"),
          left: el.scrollLeft,
        };
      });
      assert.ok(geometry.scrolled && Math.abs(geometry.top) < 1 && geometry.visible, `Machine headers must stay above scrolled rows at ${width}px`);
      assert.ok(geometry.aligned && geometry.left === left, `Columns must stay aligned after refresh at ${width}px`);
    }
    await page.setViewportSize({ width: 390, height: 844 });
    assert.equal(await table.locator("thead").isVisible(), false, "Stacked rows use inline labels");
    await page.setViewportSize({ width: 1440, height: 1000 });
    nodes = previousNodes;
    await refreshPage(page);

    const invalid = await page.evaluate(async () => {
      const { machineOrderStorageKey, loadMachineOrder } = await import("/console/static/machines.js");
      const key = machineOrderStorageKey();
      return ["broken JSON", "{}", "[null]", '["node:valid",42]', '["foreign:bad"]'].map((value) => {
        localStorage.setItem(key, value);
        const order = loadMachineOrder();
        localStorage.removeItem(key);
        return order;
      });
    });
    assert.ok(invalid.every((order) => order.length === 0), "Malformed preferences must fall back safely");
  } finally {
    await page.evaluate(async () => {
      const { state } = await import("/console/static/state.js");
      const { machineOrderStorageKey } = await import("/console/static/machines.js");
      localStorage.removeItem(machineOrderStorageKey());
      state.machineOrder = [];
      state.sort = "name";
      state.descending = false;
      state.contexts.clear();
    });
    if (await dialog.isVisible()) await page.keyboard.press("Escape");
    await page.setViewportSize({ width: 1440, height: 1000 });
    await page.unroute("**/console/api/status");
    await page.locator('.brand[href="#overview"]').click();
    await refreshPage(page);
  }
}

// Rows show how Control is installed with small icons. They are not controls:
// a context is chosen in the details, next to the actions it affects.
async function assertInstallIcons(row, expected) {
  const icons = await row.locator(".install-icon").evaluateAll((elements) => elements.map((element) => ({
    label: element.getAttribute("aria-label"), title: element.title, control: !!element.closest("button, a, [tabindex='0']:not(.machine-table)"),
    size: Math.round(element.querySelector("svg").getBoundingClientRect().width), text: element.textContent,
    dimmed: getComputedStyle(element).opacity !== "1", badge: getComputedStyle(element, "::after").content !== "none",
  })));
  const offline = (label) => label.endsWith(" · Offline"), mixed = !expected.every(offline);
  assert.deepEqual(icons, expected.map((label) => ({ label, title: label, control: false, size: 14, text: "", dimmed: false, badge: mixed && offline(label) })));
  assert.equal(await row.locator(".context-choice").count(), 0, "Rows must not switch contexts");
}
async function selectContext(page, row, label) {
  await row.locator(".machine-name").click();
  await page.locator("#dialog").getByRole("button", { name: label, exact: true }).click();
  assert.equal(await page.locator("#dialog .context-choice:focus > span").textContent(), label, "Choosing a context must keep keyboard focus");
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
}

async function assertBrandAssets(page) {
  const source = await readFile(path.join(root, "internal/gateway/consoleweb/favicon-32.png"));
  const favicon = await page.request.get(base + "/console/static/favicon-32.png");
  assert.equal(favicon.ok(), true);
  assert.match(favicon.headers()["content-type"], /image\/png/);
  assert.deepEqual(await favicon.body(), source, "The favicon must match the generated artwork");
  assert.equal(await page.locator('link[rel="icon"][type="image/png"]').getAttribute("sizes"), "32x32");
  assert.equal(await page.locator('link[rel="apple-touch-icon"]').getAttribute("sizes"), "180x180");
  const dimensions = await page.evaluate(async () => {
    const paths = ["/console/static/favicon-32.png", "/console/static/apple-touch-icon.png", "/console/static/brand-icon.png"];
    return Promise.all(paths.map(async (path) => {
      const image = new Image();
      image.src = path;
      await image.decode();
      const canvas = document.createElement("canvas");
      canvas.width = image.naturalWidth;
      canvas.height = image.naturalHeight;
      const context = canvas.getContext("2d");
      context.drawImage(image, 0, 0);
      const { data } = context.getImageData(0, 0, canvas.width, canvas.height);
      let left = canvas.width, right = -1;
      for (let y = 0; y < canvas.height; y++) {
        for (let x = 0; x < canvas.width; x++) {
          if (data[(y * canvas.width + x) * 4 + 3] > 128) {
            left = Math.min(left, x);
            right = Math.max(right, x);
          }
        }
      }
      if (data[3] !== 0 || (right - left + 1) / canvas.width < 0.9) {
        throw new Error("Icons must have transparent corners and tightly cropped content: " + path);
      }
      return [image.naturalWidth, image.naturalHeight];
    }));
  });
  assert.deepEqual(dimensions, [[32, 32], [180, 180], [64, 64]]);
  const ico = await page.request.get(base + "/console/static/favicon.ico");
  assert.equal(ico.ok(), true);
  const bytes = await ico.body();
  assert.equal(bytes.readUInt16LE(2), 1);
  assert.equal(bytes.readUInt16LE(4), 3);
  assert.deepEqual([bytes[6], bytes[22], bytes[38]], [16, 32, 48]);
  const marks = await page.locator(".brand-mark").evaluateAll((elements) => elements.map((element) => ({
    image: getComputedStyle(element).backgroundImage,
    overlay: getComputedStyle(element, "::after").content,
  })));
  assert.equal(marks.length, 2);
  assert.ok(marks.every((mark) => mark.image.includes("/console/static/brand-icon.png") && mark.overlay === "none"));
}

async function assertResourceIcons(page, gateway = false) {
  if (gateway) {
    const labels = page.locator(".gateway-metrics .resource-label");
    assert.deepEqual(await labels.allTextContents(), ["CPU", "Memory", "State disk"]);
    assert.equal(await labels.locator("svg").count(), 0, "Gateway readings use plain labels");
    return;
  }
  const hasGPU = await page.locator('.machine-table [data-sort="gpu"]').count() > 0;
  const labels = page.locator(".machine-table .sort-button:has(> svg)");
  assert.deepEqual(
    await labels.evaluateAll((elements) => elements.map((element) => {
      const svg = element.firstElementChild;
      return {
        label: element.childNodes[1].textContent,
        icon: svg.tagName,
        hidden: svg.getAttribute("aria-hidden"),
        width: getComputedStyle(svg).width,
        height: getComputedStyle(svg).height,
        visible: getComputedStyle(svg).opacity,
      };
    })),
    ["CPU", ...(hasGPU ? ["GPU/NPU"] : []), "Memory", "Disk"].map((label) => ({
      label,
      icon: "svg",
      hidden: "true",
      width: "16px",
      height: "16px",
      visible: "1",
    })),
    "Resource labels should have leading decorative icons",
  );
}

async function assertStartupCommands(page, snapshot) {
  // Only commands are inspected. Never execute installers or register real OS services.
  let nodes, records = [], requests = [], conflict = false, uncertain = false;
  const attempts = [];
  const startupRoute = (route) => {
    const body = route.request().postDataJSON();
    attempts.push(body);
    return route.fulfill({ json: {
      status: nodes[0].os === "windows" && body.mode === "system" ? "accepted" : "manual",
      reason: "Local installation requires administrator permission",
    } });
  };
  const original = { ...snapshot.nodes[0], id: "startup-fixture", name: "startup-worker", runAs: "user", online: false };
  const statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes } });
  const installationsRoute = async (route) => {
    if (route.request().method() === "GET") return route.fulfill({ json: records });
    const body = route.request().postDataJSON();
    requests.push(body);
    if (uncertain) return route.abort();
    if (conflict && !body.force) return route.fulfill({ status: 409, body: "name has an existing invitation" });
    return route.fulfill({ json: {
      id: "startup-invitation",
      hybridId: body.serviceMode === "hybrid" ? "startup-invitation" : undefined,
      extendSystem: body.extendSystem,
      serviceMode: body.serviceMode,
      expiresAt: new Date(Date.now() + 900000).toISOString(),
      command: body.os === "windows"
        ? "irm 'https://example.test/install/fixture'|iex"
        : "curl -fsSL 'https://example.test/install/fixture' | " + (body.serviceMode === "system" ? "sudo bash" : "bash"),
    } });
  };
  await page.route("**/console/api/status", statusRoute);
  await page.route("**/console/api/fleet/nodes/*/startup", startupRoute);
  await page.route("**/console/api/fleet/installations", installationsRoute);
  const selectMode = async (mode) => {
    await page.locator('#modal-form select[name="serviceMode"]').locator("xpath=preceding-sibling::button[1]").click();
    await page.locator(`[role=option][data-value="${mode}"]`).click();
  };
  const refresh = () => refreshPage(page);
  const open = async (os, drawer = false) => {
    nodes = [{ ...original, os }];
    await refresh();
    await page.getByRole("button", { name: "Actions for startup-worker", exact: true }).click();
    if (drawer) {
      await page.getByRole("menuitem", { name: "View details", exact: true }).click();
      const actions = page.locator(".drawer-actions"),
        more = actions.getByRole("button", { name: "More actions for startup-worker", exact: true }),
        menu = page.getByRole("menu", { name: "Actions for startup-worker", exact: true });
      assert.equal(await actions.getByRole("button", { name: "Startup context", exact: true }).count(), 0);
      assert.equal(await actions.getByRole("button", { name: "Unregister", exact: true }).count(), 0);
      assert.equal(await actions.getByRole("button", { name: "Rename", exact: true }).isVisible(), true);
      assert.equal(await actions.getByRole("button", { name: "Disable", exact: true }).isVisible(), true);
      await more.press("ArrowDown");
      assert.deepEqual(await menu.getByRole("menuitem").allTextContents(), ["Startup context", "Gateway proxy", "Unregister"]);
      await refresh();
      assert.equal(await menu.isVisible(), true, "Polling must preserve drawer overflow menus");
      assert.equal(await more.getAttribute("aria-expanded"), "true");
      const box = await menu.boundingBox(), viewport = page.viewportSize();
      assert.ok(box.x >= 8 && box.y >= 8 && box.x + box.width <= viewport.width - 8 && box.y + box.height <= viewport.height - 8);
      await page.keyboard.press("End");
      assert.equal(await menu.getByRole("menuitem", { name: "Unregister", exact: true }).evaluate((element) => element === document.activeElement), true);
      await page.keyboard.press("Escape");
      assert.equal(await page.locator("dialog.machine-drawer").isVisible(), true, "Escape should close only the menu");
      assert.equal(await more.evaluate((element) => element === document.activeElement), true);
      await more.click();
      await menu.getByRole("menuitem", { name: "Startup context", exact: true }).click();
    } else await page.getByRole("menuitem", { name: "Startup context", exact: true }).click();
  };
  for (const os of ["windows", "linux", "darwin"]) {
    requests = [];
    if (os === "darwin") await page.setViewportSize({ width: 390, height: 844 });
    await open(os, os !== "linux");
    assert.equal(requests.length, 0, "Opening the dialog must not create an invitation");
    const config = os === "windows" ? "C:\\User's profile\\node.json" : "/home/user's profile/node.json";
    await page.getByLabel("Existing node configuration, optional").fill(config);
    if (os !== "windows") {
      // Reusing the User name cannot reserve a new root-owned identity.
      await page.getByLabel("New System routing name").fill(original.name);
      await page.locator("#modal-form button[type=submit]").click();
      await page.locator(".form-error").filter({ hasText: "unused System routing name" }).waitFor();
      assert.equal(requests.length, 0);
      await page.getByLabel("New System routing name").fill("startup-system");
    }
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#secret-value").waitFor();
    const command = await page.locator("#secret-value").textContent();
    if (os === "windows") {
      assert.equal(command, "control --config 'C:\\User''s profile\\node.json' service start --mode auto");
      assert.equal(requests.length, 0, "Windows in-place migration needs no invitation");
      await refresh();
      assert.match(await page.locator("#startup-progress").textContent(), /Waiting/);
      nodes[0] = { ...nodes[0], online: true, runAs: "system" };
      await refresh();
      assert.match(await page.locator("#startup-progress").textContent(), /online in System context/);
    } else {
      assert.equal(command, "control --config '/home/user'\\''s profile/node.json' service uninstall --mode user &&\ncurl -fsSL 'https://example.test/install/fixture' | sudo bash");
      assert.equal(requests.length, 1);
      assert.equal(requests[0].name, "startup-system");
      assert.equal(requests[0].serviceMode, "system");
      assert.equal(requests[0].os, os);
      assert.match(await page.locator("#dialog-body").textContent(), /not migrated/);
    }
    await page.getByRole("button", { name: "Done", exact: true }).click();

    requests = [];
    await open(os);
    if (os === "linux") await page.getByLabel("New System routing name").fill("invalid hidden name");
    await selectMode("hybrid");
    assert.equal(await page.locator("#system-name-field").isVisible(), false);
    assert.equal(await page.locator('input[name="systemName"]').isDisabled(), true);
    await page.getByLabel("Existing node configuration, optional").fill(config);
    if (os === "linux") conflict = true;
    await page.locator("#modal-form button[type=submit]").click();
    if (conflict) {
      await page.locator("#force-confirm").check();
      assert.equal(requests.length, 1, "A conflict must not automatically retry");
      await page.locator("#modal-form button[type=submit]").click();
      assert.equal(requests.at(-1).force, true);
      conflict = false;
    }
    await page.locator("#secret-value").waitFor();
    assert.equal(requests.at(-1).name, original.name);
    assert.equal(requests.at(-1).serviceMode, "hybrid");
    const hybrid = await page.locator("#secret-value").textContent();
    assert.doesNotMatch(hybrid, /service uninstall|--mode hybrid/);
    assert.doesNotMatch(hybrid, /powershell\.exe|EncodedCommand|NoProfile -c/);
    assert.match(hybrid, /CONTROL_CONFIG/);
    assert.match(hybrid, /https:\/\/example.test\/install\/fixture/);
    if (os === "windows") {
      assert.match(hybrid, /C:\\User''s profile\\node.json/);
      assert.match(hybrid, /finally/);
    } else {
      assert.ok(hybrid.startsWith("CONTROL_CONFIG='/home/user'\\''s profile/node.json' bash -c '"));
      assert.doesNotMatch(hybrid, /sudo bash/);
    }
    records = [
      { id: "startup-invitation", redeemedId: original.id },
      { id: "system-invitation", hybridId: "startup-invitation", hybridRole: "system", redeemedId: "system-fixture" },
    ];
    nodes[0] = { ...nodes[0], online: true };
    await refresh();
    assert.match(await page.locator("#enrollment-progress").textContent(), /Waiting for both/);
    nodes.push({ ...original, id: "system-fixture", name: original.name + "-system", os, online: true });
    await refresh();
    assert.match(await page.locator("#enrollment-progress").textContent(), /Waiting for both/);
    nodes[1].runAs = "system";
    await refresh();
    assert.match(await page.locator("#enrollment-progress").textContent(), /online in User and System contexts/);
    await page.getByRole("button", { name: "Done", exact: true }).click();
    records = [];
    await page.setViewportSize({ width: 1440, height: 1000 });
  }
  await open("linux");
  await selectMode("hybrid");
  nodes.push({ ...original, id: "existing-system", name: original.name + "-system", os: "linux", runAs: "system" });
  await refresh();
  requests = [];
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator(".form-error").filter({ hasText: "already registered" }).waitFor();
  assert.equal(requests.length, 0, "Existing companions must not be replaced");
  await page.getByRole("button", { name: "Cancel", exact: true }).click();

  await open("linux");
  nodes[0].runAs = "system";
  await refresh();
  requests = [];
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator(".form-error").filter({ hasText: "machine changed" }).waitFor();
  assert.equal(requests.length, 0, "A stale dialog must not generate an installation");
  await page.getByRole("button", { name: "Cancel", exact: true }).click();

  await page.getByRole("button", { name: "startup-worker", exact: true }).click();
  await page.getByRole("button", { name: "More actions for startup-worker", exact: true }).click();
  assert.deepEqual(await page.locator("#machine-menu").getByRole("menuitem").allTextContents(), ["Startup context", "Gateway proxy", "Unregister"]);
  await page.getByRole("menuitem", { name: "Startup context", exact: true }).click();
  await page.getByLabel("New User routing name").fill("new-user");
  const guidance = await page.locator("#dialog").textContent();
  assert.match(guidance || "", /fresh profile[\s\S]*CONTROL_CONFIG/, "Extension must explain the fresh User profile workaround");
  assert.match(guidance || "", /revoking this invitation also revokes/, "Extension must explain paired revocation");
  const before = attempts.length;
  await page.getByRole("button", { name: "Create Hybrid invitation" }).click();
  await page.locator("#secret-value").waitFor();
  assert.match(await page.locator("#dialog").textContent() || "", /CONTROL_CONFIG[\s\S]*revokes the original System credential/);
  assert.equal(requests.at(-1).extendSystem, original.id);
  assert.equal(requests.at(-1).name, "new-user");
  assert.equal(attempts.length, before, "Generating an extension must not change the running System service");
  await page.getByRole("button", { name: "Done", exact: true }).click();
  await page.getByRole("button", { name: "startup-worker", exact: true }).click();
  await page.getByRole("button", { name: "More actions for startup-worker", exact: true }).click();
  await page.keyboard.press("End");
  await page.keyboard.press("Enter");
  await page.getByLabel("Type startup-worker to confirm").waitFor();
  await page.getByRole("button", { name: "Cancel", exact: true }).click();

  // Lost mutation responses never create a second invitation automatically.
  await open("linux");
  await selectMode("hybrid");
  requests = [];
  uncertain = true;
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator(".form-error").filter({ hasText: "Refresh" }).waitFor();
  assert.equal(requests.length, 1);
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await page.unroute("**/console/api/status", statusRoute);
  await page.unroute("**/console/api/fleet/nodes/*/startup", startupRoute);
  await page.unroute("**/console/api/fleet/installations", installationsRoute);
  await refresh();
}

async function assertWorkerSecrets(page) {
  const assertPanel = async () => {
    const panel = page.locator("dialog.secrets-drawer");
    await panel.waitFor();
    const box = await panel.boundingBox(), viewport = page.viewportSize();
    assert.ok(Math.abs(box.x + box.width - viewport.width) < 1, "Secrets panel must sit against the right edge");
    assert.ok(Math.abs(box.y) < 1 && Math.abs(box.height - viewport.height) < 1, "Secrets panel must fill the viewport height");
  };
  const assertMaskedEntry = async () => {
    await assertPanel();
    const input = page.getByLabel("Secret value", { exact: true });
    assert.equal(await input.evaluate((element) => element.tagName), "TEXTAREA", "Avoid HTML inputs that Safari classifies as passwords when CSS-masked");
    assert.equal(await input.getAttribute("rows"), "1");
    assert.equal(await input.getAttribute("wrap"), "off");
    assert.equal(await input.getAttribute("aria-multiline"), "false");
    assert.equal(await input.getAttribute("autocomplete"), "off");
    assert.equal(await input.evaluate((element) => getComputedStyle(element).getPropertyValue("-webkit-text-security")), "disc", "Non-password secret inputs must remain masked");
    assert.equal(await page.locator("#secret-editor input, #secret-editor form").count(), 0);
    assert.equal(await input.evaluate((element) => element.closest("form")), null, "Worker entry must not submit a website credential form");
    assert.equal(await page.locator("#secret-editor [name]").count(), 0, "Avoid username/password-like field names");
    assert.equal(await page.getByLabel("Secret name", { exact: true }).evaluate((element) => element.tagName), "TEXTAREA");
    for (const field of [input, page.getByLabel("Secret name", { exact: true })]) {
      assert.equal(await field.evaluate((element) => element.getBoundingClientRect().height), 38, "Secret editor must stay exactly one input line high");
      assert.equal(await field.evaluate((element) => getComputedStyle(element).resize), "none", "Single-line editors must not have resize handles");
    }
    assert.equal(await page.getByRole("button", { name: /^(Save|Replace) secret$/ }).getAttribute("type"), "button");
  };
  const open = async () => {
    await page.getByRole("button", { name: "Actions for browser-worker", exact: true }).click();
    await page.getByRole("menuitem", { name: "Secrets", exact: true }).click();
    await page.getByRole("dialog", { name: "Secrets on browser-worker", exact: true }).waitFor();
    await assertPanel();
    assert.deepEqual(await page.locator(".secret-table th").allTextContents(), ["Name", "Updated", "Actions"]);
    assert.ok(!(await page.locator(".secret-table").textContent()).includes(" ago"), "Only the update timestamp should be shown, not relative age");
  };
  const requests = [];
  const observe = (request) => {
    if (request.method() === "PUT" && request.url().includes("/secrets/")) requests.push(request.postData());
  };
  page.on("request", observe);
  await open();
  await page.getByRole("button", { name: "Add secret", exact: true }).click();
  await page.getByLabel("Secret name", { exact: true }).fill("cancelled.password");
  await page.getByLabel("Secret value", { exact: true }).fill("private-cancelled-create");
  await page.mouse.click(10, 100);
  assert.ok(await page.locator("#secret-editor").isVisible(), "A backdrop click discarded a draft outside a form");
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await page.getByText("No secrets defined.", { exact: true }).waitFor();
  await assertPanel();
  assert.equal(await page.locator("#secret-editor").count(), 0, "Create Cancel must clear inputs and return to the list");
  assert.equal(requests.length, 0, "Create Cancel must not write");
  await page.getByRole("button", { name: "Add secret", exact: true }).click();
  await page.getByLabel("Secret name", { exact: true }).waitFor();
  assert.equal(await page.getByLabel("Secret name", { exact: true }).evaluate((element) => element === document.activeElement), true, "New secret entry should focus its name");
  await page.getByLabel("Secret name", { exact: true }).fill("browser.password");
  await assertMaskedEntry();
  await page.getByLabel("Secret name", { exact: true }).fill("invalid/name");
  await page.getByLabel("Secret value", { exact: true }).fill("private-browser-secret-世界");
  await page.getByRole("button", { name: "Save secret", exact: true }).click();
  assert.equal(requests.length, 0, "Invalid names must fail before encryption or a write");
  assert.equal(await page.getByLabel("Secret name", { exact: true }).evaluate((element) => element.validity.valid), false);
  await page.getByLabel("Secret name", { exact: true }).fill("browser.password");
  await page.getByLabel("Secret value", { exact: true }).press("End");
  await page.getByLabel("Secret value", { exact: true }).press("Enter");
  assert.equal(await page.getByLabel("Secret value", { exact: true }).inputValue(), "private-browser-secret-世界", "Enter must not insert a newline or submit");
  assert.equal(requests.length, 0);
  await page.getByLabel("Secret value", { exact: true }).fill("private-browser-secret-世界\nsecond-line");
  await page.getByRole("button", { name: "Save secret", exact: true }).click();
  assert.equal(requests.length, 0, "Multiline pastes must be rejected, not silently changed or sent");
  assert.equal(await page.getByLabel("Secret value", { exact: true }).evaluate((element) => element.validity.valid), false);
  await page.getByLabel("Secret value", { exact: true }).fill("private-browser-secret-世界");
  await page.getByRole("button", { name: "Save secret", exact: true }).click();
  await page.locator("#secret-editor").waitFor({ state: "detached" });
  await page.getByRole("dialog", { name: "Secrets on browser-worker", exact: true }).waitFor();
  await assertPanel();
  assert.equal(await page.locator(".secret-table tbody tr").count(), 1, "Creation must return to the refreshed list");
  await page.getByRole("button", { name: "Replace browser.password", exact: true }).waitFor();
  assert.equal(requests.length, 1);
  assert.ok(!requests[0].includes("private-browser-secret"), "Browser must send ciphertext, not plaintext");
  let record = JSON.parse(await readFile(path.join(dir, "node-state/secrets/values.json"), "utf8"))["browser.password"];
  assert.equal(record.value, "private-browser-secret-世界", "Go must decrypt the browser's Web Crypto envelope");
  const created = record.createdAt;
  assert.equal(record.createdAt, record.updatedAt);
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  await open();
  assert.ok(!(await page.locator("#dialog-body").textContent()).includes("private-browser-secret"));
  const replace = page.getByRole("button", { name: "Replace browser.password", exact: true });
  assert.equal(await replace.locator("svg").count(), 1);
  assert.equal(await replace.textContent(), "", "Row actions must be icons, not text buttons");
  assert.equal(await page.getByRole("button", { name: "Add secret", exact: true }).textContent(), "", "Add action must use an accessible plus icon");
  await replace.click();
  await page.getByLabel("Secret value", { exact: true }).waitFor();
  assert.equal(await page.getByLabel("Secret value", { exact: true }).evaluate((element) => element === document.activeElement), true, "Editing must focus the value rather than the read-only name");
  assert.equal(await page.getByLabel("Secret value", { exact: true }).inputValue(), "");
  await assertMaskedEntry();
  await page.getByLabel("Secret value", { exact: true }).fill("private-browser-replacement");
  await page.getByRole("button", { name: "Replace secret", exact: true }).click();
  await page.locator("#secret-editor").waitFor({ state: "detached" });
  await page.getByRole("dialog", { name: "Secrets on browser-worker", exact: true }).waitFor();
  await assertPanel();
  assert.equal(await page.locator(".secret-table tbody tr").count(), 1, "Editing must return to the refreshed list without duplicating entries");
  record = JSON.parse(await readFile(path.join(dir, "node-state/secrets/values.json"), "utf8"))["browser.password"];
  assert.equal(record.value, "private-browser-replacement");
  assert.equal(record.createdAt, created);
  assert.notEqual(record.updatedAt, created);
  const updated = await page.evaluate(async (value) => (await import("/console/static/ui.js")).date(value), record.updatedAt);
  assert.equal(await page.locator(".secret-table tbody td").nth(1).textContent(), updated, "The returned list must show the new update timestamp");
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  const metadataURL = "**/console/api/fleet/nodes/*/secrets";
  const longName = "vpn." + "x".repeat(124);
  const metadataRoute = async (route) => {
    const response = await route.fetch(), listing = await response.json();
    listing.secrets.push({ name: longName, createdAt: "2020-01-01T12:34:56Z", updatedAt: "2026-11-03T12:34:56Z" });
    await route.fulfill({ response, json: listing });
  };
  await page.route(metadataURL, metadataRoute);
  await open();
  assert.equal(await page.getByRole("button", { name: "Delete " + longName, exact: true }).locator("svg").count(), 1);
  for (const width of [320, 390, 768, 1440]) {
    await page.setViewportSize({ width, height: 844 });
    await assertPanel();
    assert.ok(await page.evaluate(() => {
      const panel = document.querySelector("dialog.secrets-drawer"), table = panel.querySelector(".table-wrap");
      return document.documentElement.scrollWidth <= innerWidth && panel.scrollWidth <= panel.clientWidth && table.scrollWidth <= table.clientWidth;
    }), "Secret metadata must fit without horizontal scrolling, including long names and dates");
  }
  await page.unroute(metadataURL, metadataRoute);
  await page.setViewportSize({ width: 1440, height: 1000 });
  await page.getByRole("button", { name: "Replace browser.password", exact: true }).click();
  await page.getByLabel("Secret value", { exact: true }).fill("private-cancelled-value");
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  assert.equal(requests.length, 2, "Cancel must not write a secret");
  assert.equal(await page.locator("#secret-editor").count(), 0);
  await page.getByRole("button", { name: "Replace browser.password", exact: true }).waitFor();
  await assertPanel();
  record = JSON.parse(await readFile(path.join(dir, "node-state/secrets/values.json"), "utf8"))["browser.password"];
  assert.equal(record.value, "private-browser-replacement", "Edit Cancel must leave the stored value unchanged");
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  await open();
  const remove = page.getByRole("button", { name: "Delete browser.password", exact: true });
  assert.equal(await remove.locator("svg").count(), 1);
  assert.equal(await remove.textContent(), "");
  await remove.click();
  await page.getByRole("button", { name: "Delete secret", exact: true }).waitFor();
  await assertPanel();
  await page.getByRole("button", { name: "Delete secret", exact: true }).click();
  await page.locator("#modal-form").waitFor({ state: "detached" });
  await open();
  await page.getByText("No secrets defined.", { exact: true }).waitFor();
  await page.getByRole("button", { name: "Add secret", exact: true }).click();
  await page.getByLabel("Secret name", { exact: true }).fill("uncertain.password");
  await page.getByLabel("Secret value", { exact: true }).fill("private-uncertain-value");
  const abortWrite = (route) => route.request().method() === "PUT" ? route.abort() : route.continue();
  await page.route("**/console/api/fleet/nodes/*/secrets/*", abortWrite);
  await page.getByRole("button", { name: "Save secret", exact: true }).click();
  await page.locator(".form-error").filter({ hasText: "response was lost" }).waitFor();
  assert.equal(requests.length, 3, "An uncertain write must not be retried");
  assert.equal(await page.getByLabel("Secret value", { exact: true }).inputValue(), "", "Failed submissions must clear the value field");
  assert.ok(!(await page.evaluate(() => JSON.stringify(localStorage))).includes("private-"));
  await page.unroute("**/console/api/fleet/nodes/*/secrets/*", abortWrite);
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await page.getByText("No secrets defined.", { exact: true }).waitFor();
  await assertPanel();
  assert.equal(requests.length, 3, "Cancel after an uncertain write must not replay it");
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  await open();
  await page.getByRole("button", { name: "Add secret", exact: true }).click();
  await page.getByLabel("Secret name", { exact: true }).fill("refresh.password");
  await page.getByLabel("Secret value", { exact: true }).fill("private-refresh-value");
  const failList = (route) => route.abort();
  await page.route(metadataURL, failList);
  await page.getByRole("button", { name: "Save secret", exact: true }).click();
  await page.getByText("The secret was saved, but the list could not be refreshed. Reload the list to inspect its metadata.", { exact: true }).waitFor();
  await assertPanel();
  assert.equal(await page.locator("#secret-editor").count(), 0, "A failed list refresh must not offer to repeat the successful write");
  assert.equal(requests.length, 4);
  await page.unroute(metadataURL, failList);
  await page.getByRole("button", { name: "Reload secrets", exact: true }).click();
  await page.getByRole("button", { name: "Replace refresh.password", exact: true }).waitFor();
  assert.equal(requests.length, 4, "Reload must only read metadata, never repeat a successful write");
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  page.off("request", observe);
}

async function assertProxyChips(page, snapshot) {
  const baseNode = { ...snapshot.nodes[0], online: true, status: "summary", disabled: false, controlPending: false, activeCount: 0, proxyEndpoints: [], gatewayProxy: undefined },
    endpoint = "http://10.20.0.5:3128",
    host = { ...baseNode, id: "proxy-host", name: 'bridge "<img src=x onerror=alert(1)>', proxyEndpoints: [{ url: endpoint, managed: true, state: "unavailable", dependents: { invitations: 0, children: 0, retiring: 0 } }] },
    child = { ...baseNode, id: "proxy-child", name: "proxy-child", gatewayProxy: { url: endpoint, worker: host.id } },
    direct = { ...baseNode, id: "direct", name: "direct" },
    user = { ...baseNode, id: "proxy-pair-user", name: "proxy-pair", hybridId: "proxy-pair", hybridRole: "user", runAs: "user", gatewayProxy: { url: endpoint, worker: host.id } },
    system = { ...baseNode, id: "proxy-pair-system", name: "proxy-pair-system", hybridId: "proxy-pair", hybridRole: "system", runAs: "system", proxyEndpoints: [{ url: "http://10.20.0.6:3128", state: "unchecked" }] },
    fixture = { ...snapshot, nodes: [host, child, direct, user, system] };
  const statusRoute = (route) => route.fulfill({ json: fixture });
  await page.route("**/console/api/status", statusRoute);
  const row = (id) => page.locator(`.machine-table tbody tr[data-id="${id}"]`);
  const chips = (id) => row(id).locator(".proxy-tag");
  const close = () => page.getByRole("button", { name: "Close dialog", exact: true }).click();
  try {
    await waitForModule(page, idle);
    await page.evaluate(async () => {
      const { state } = await import("/console/static/state.js");
      state.contexts.clear();
      state.filter = "all";
      state.search = "";
    });
    await pageLink(page, "machines");
    await refreshPage(page);
    await row(host.id).waitFor();
    assert.deepEqual(await chips(host.id).allTextContents(), ["Proxy"], "Hosting with zero dependents must still have a chip");
    assert.deepEqual(await chips(child.id).allTextContents(), ["Via proxy"]);
    assert.equal(await chips(direct.id).count(), 0, "Direct and legacy nodes must not get guessed proxy roles");
    assert.equal(await row(host.id).locator(".status-column .badge").textContent(), "Idle", "An unavailable proxy must not replace machine status");
    const gateway = snapshot.gateway.url;
    assert.ok((await chips(host.id).getAttribute("title")).includes(gateway));
    assert.ok((await chips(child.id).getAttribute("title")).includes(gateway));
    assert.ok((await chips(child.id).getAttribute("title")).includes(host.name), "The tooltip must resolve the proxy's fleet alias");
    assert.equal(await page.locator(".machine-table img").count(), 0, "Tooltip metadata must remain escaped text");
    assert.equal(await chips(child.id).getAttribute("onerror"), null);
    await chips(child.id).focus();
    assert.equal(await chips(child.id).evaluate((el) => el === document.activeElement), true, "Chip descriptions must be keyboard focusable");
    await row(host.id).locator(".machine-name").click();
    assert.deepEqual(await page.locator(".proxy-tags .proxy-tag").allTextContents(), ["Proxy"]);
    await page.locator(".drawer-section small").filter({ hasText: "unavailable" }).waitFor();
    assert.equal(await page.locator(".drawer-status .proxy-tag").count(), 0, "Configuration chips must be separate from status");
    await close();

    host.proxyEndpoints[0].dependents = { invitations: 0, children: 2, retiring: 1, machines: 1 };
    await refreshPage(page);
    await row(host.id).locator(".machine-name").click();
    const proxySection = page.locator(".drawer-section").filter({ has: page.getByRole("heading", { name: "Gateway proxy", exact: true }) });
    assert.ok((await proxySection.textContent()).includes("1 machine"));
    assert.ok(!/children|retiring|0 invitations/.test(await proxySection.textContent()), "The summary must not expose internal context counts or removal waits");
    await close();
    const dependents = async (data) => (await import("/console/static/proxy.js")).dependentsText(data);
    assert.equal(await page.evaluate(dependents, { invitations: 0, children: 0, retiring: 1, machines: 0 }), "", "A removal wait belongs in settings, not the summary");
    assert.equal(await page.evaluate(dependents, { invitations: 1, children: 2, retiring: 0 }), " · 2 contexts, 1 pending invitation", "Older gateway counts must not be mislabeled as machines");

    host.online = false;
    host.status = "offline";
    host.proxyEndpoints[0].state = "offline";
    child.online = false;
    child.status = "offline";
    await refreshPage(page);
    assert.deepEqual(await chips(host.id).allTextContents(), ["Proxy"], "Offline does not disable proxy hosting");
    assert.deepEqual(await chips(child.id).allTextContents(), ["Via proxy"], "Offline does not clear configured routing");
    assert.equal(await row(child.id).locator(".status-column .badge").textContent(), "Offline");
    child.gatewayProxy.worker = "missing-worker";
    await refreshPage(page);
    assert.ok((await chips(child.id).getAttribute("title")).includes(endpoint), "Unknown or external proxy workers must retain the configured endpoint");
    assert.ok(!(await chips(child.id).getAttribute("title")).includes(host.name), "A missing worker must not borrow an unrelated machine's name");

    host.proxyEndpoints = [];
    child.gatewayProxy = undefined;
    await refreshPage(page);
    assert.equal(await chips(host.id).count(), 0, "Disabling hosting must remove Proxy");
    assert.equal(await chips(child.id).count(), 0, "Switching to direct must remove Via proxy");
    await row(direct.id).locator(".machine-name").click();
    assert.equal(await page.getByRole("heading", { name: "Gateway proxy", exact: true }).count(), 0, "Disabled hosting must not occupy a drawer section");
    assert.equal(await page.locator('.drawer-section [data-action="worker-proxy"]').count(), 0);
    await page.getByRole("button", { name: "More actions for direct", exact: true }).click();
    await page.getByRole("menuitem", { name: "Gateway proxy", exact: true }).waitFor();
    await page.keyboard.press("Escape");
    await close();
    assert.deepEqual(await chips(user.id).allTextContents(), ["Proxy", "Via proxy"], "Grouped rows must include roles configured in either context");
    assert.equal(await row(user.id).getAttribute("data-id"), user.id);
    await row(user.id).locator(".machine-name").click();
    assert.deepEqual(await page.locator(".proxy-tags .proxy-tag").allTextContents(), ["Via proxy"], "A drawer must describe only its explicitly selected context");
    await close();
    await selectContext(page, row(user.id), "System");
    await row(system.id).waitFor();
    assert.deepEqual(await chips(system.id).allTextContents(), ["Proxy", "Via proxy"]);
    await row(system.id).locator(".machine-name").click();
    assert.deepEqual(await page.locator(".proxy-tags .proxy-tag").allTextContents(), ["Proxy"]);
    await close();

    for (const readiness of ["ready", "stale", "unchecked", "unavailable"]) {
      system.proxyEndpoints[0].state = readiness;
      await refreshPage(page);
      assert.deepEqual(await chips(system.id).allTextContents(), ["Proxy", "Via proxy"], "Readiness must not change configuration chips");
    }
    await page.setViewportSize({ width: 360, height: 800 });
    await row(system.id).scrollIntoViewIfNeeded();
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "Proxy and context chips must wrap on narrow screens");
    assert.equal(await chips(system.id).count(), 2);
    await page.setViewportSize({ width: 1440, height: 1000 });
    await page.locator('.brand[href="#overview"]').click();
    await row(system.id).waitFor();
    assert.deepEqual(await chips(system.id).allTextContents(), ["Proxy", "Via proxy"], "Overview must show the same role chips");
  } finally {
    await page.setViewportSize({ width: 1440, height: 1000 });
    await page.unroute("**/console/api/status", statusRoute);
    await page.evaluate(async () => { (await import("/console/static/state.js")).state.contexts.clear(); });
    await refreshPage(page);
  }
}

async function assertProxyChoicesRecoverInOpenForm(page, snapshot) {
  const host = { ...snapshot.nodes[0], id: "recovering-proxy", name: "recovering-proxy", online: true, disabled: false,
    proxyEndpoints: [{ url: "http://10.0.0.5:3128", state: "unchecked", managed: true }] };
  const statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [host] } });
  let submissions = 0;
  const observe = (request) => {
    if (request.method() === "POST" && request.url().endsWith("/console/api/fleet/installations")) submissions++;
  };
  page.on("request", observe);
  await page.route("**/console/api/status", statusRoute);
  try {
    await waitForModule(page, idle);
    await pageLink(page, "machines");
    await refreshPage(page);
    await page.locator(".heading-actions [data-action=add]").click();
    const form = page.locator("#modal-form");
    await form.locator('input[name="name"]').fill("retained-machine");
    await form.locator('select[name="os"]').selectOption("windows");
    await form.locator('select[name="serviceMode"]').selectOption("hybrid");
    assert.equal(await form.locator('select[name="connection"]').count(), 0, "Direct-only setup must not show an unusable proxy choice");
    await page.locator("#installation-proxy-status").filter({ hasText: "Configured proxies are not ready yet" }).waitFor();
    await form.locator('input[name="name"]').focus();
    host.proxyEndpoints[0].state = "ready";
    await refreshPage(page);
    await form.locator('select[name="connection"]').waitFor({ state: "attached" });
    assert.equal(await form.locator('input[name="name"]').inputValue(), "retained-machine");
    assert.equal(await form.locator('select[name="os"]').inputValue(), "windows");
    assert.equal(await form.locator('select[name="serviceMode"]').inputValue(), "hybrid");
    assert.equal(await form.locator('input[name="name"]').evaluate((input) => input === document.activeElement), true, "Refreshing proxy choices must preserve editing focus");
    assert.equal(await form.locator('select[name="connection"]').inputValue(), "direct", "New readiness must not automatically choose proxy routing");
    assert.ok(await page.locator("#installation-proxy-status").isHidden());
    await form.locator('select[name="connection"]').selectOption("proxy");
    assert.equal(await form.locator('select[name="proxyWorker"]').inputValue(), host.id);
    assert.equal(await form.locator('select[name="proxyUrl"]').inputValue(), host.proxyEndpoints[0].url);
    host.proxyEndpoints[0].state = "unavailable";
    await refreshPage(page);
    assert.equal(await form.locator('select[name="connection"]').inputValue(), "proxy", "Losing readiness must not silently switch to Direct");
    await page.locator("#installation-proxy-status").filter({ hasText: "Your choice is preserved" }).waitFor();
    await form.locator("button[type=submit]").click();
    await form.locator(".form-error").filter({ hasText: "selected proxy is not ready" }).waitFor();
    assert.equal(submissions, 0, "Unready routing must fail before sending an invitation");
    host.proxyEndpoints[0].state = "ready";
    await refreshPage(page);
    assert.equal(await form.locator('select[name="connection"]').inputValue(), "proxy");
    assert.equal(await form.locator('select[name="proxyWorker"]').inputValue(), host.id);
    assert.equal(await form.locator('select[name="proxyUrl"]').inputValue(), host.proxyEndpoints[0].url);
    assert.ok(await page.locator("#installation-proxy-status").isHidden());
    assert.equal(submissions, 0, "Recovering readiness must not retry creation");
    await form.locator('[data-action="close"]').click();
    await refreshPage(page);
    assert.equal(await page.locator("#modal-form").count(), 0, "Readiness refresh must not reopen a dismissed form");
  } finally {
    page.off("request", observe);
    await page.unroute("**/console/api/status", statusRoute);
    await refreshPage(page);
  }
}

async function assertHybridRename(page, snapshot) {
  const base = { ...snapshot.nodes[0], online: false, disabled: false, controlPending: false },
    user = { ...base, id: "rename-user", name: "vm.host", hybridId: "rename-pair", hybridRole: "user" },
    system = { ...base, id: "rename-system", name: "old-host-system", hybridId: "rename-pair", hybridRole: "system" },
    single = { ...base, id: "rename-single", name: "standalone-system", hybridId: undefined, hybridRole: undefined };
  const statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [user, system, single] } });
  const writes = [];
  let conflict = true;
  const renameRoute = async (route) => {
    if (route.request().method() !== "PATCH") return route.fallback();
    const body = route.request().postDataJSON(),
      id = new URL(route.request().url()).pathname.split("/").pop();
    writes.push({ id, ...body });
    if (conflict) {
      conflict = false;
      return route.fulfill({ status: 409, body: "name has an existing invitation" });
    }
    if (id === user.id) {
      user.name = body.name;
      system.name = body.name + "-system";
    } else {
      assert.equal(id, single.id);
      single.name = body.name;
    }
    await route.fulfill({ json: { name: body.name } });
  };
  await page.route("**/console/api/status", statusRoute);
  await page.route("**/console/api/fleet/nodes/*", renameRoute);
  try {
    await refreshPage(page);
    for (const context of ["System", "User"]) {
      const row = page.locator(".machine-table tbody tr").filter({ has: page.getByRole("button", { name: user.name, exact: true }) });
      await selectContext(page, row, context);
      await row.getByRole("button", { name: "Actions for " + user.name, exact: true }).click();
      assert.match(await page.locator("#machine-menu .menu-target").textContent(), new RegExp(context + " context$"), "The menu must name the context it acts on");
      await page.locator("#machine-menu").getByRole("menuitem", { name: "Rename", exact: true }).click();
      const input = page.getByLabel("New name");
      assert.equal(await input.inputValue(), user.name, "Host rename must start with User's base alias regardless of the selected context");
      assert.equal(await input.getAttribute("maxlength"), "56");
      await page.locator("#modal-form").getByText(/renames both Hybrid contexts together/).waitFor();
      const name = context === "System" ? "vm.renamed" : "vm.again";
      await input.fill(name);
      await page.locator("#modal-form button[type=submit]").click();
      if (context === "System") {
        await page.locator("#force-confirm").waitFor();
        assert.equal(user.name, "vm.host", "A conflict must not change either alias");
        assert.equal(system.name, "old-host-system");
        assert.equal(writes.length, 1, "Conflicts must not trigger automatic retries");
        await page.locator("#force-confirm").check();
        await page.locator("#modal-form button[type=submit]").click();
      }
      await page.locator("#modal-form").waitFor({ state: "detached" });
      await page.getByRole("button", { name, exact: true }).waitFor();
      assert.equal(writes.at(-1).id, user.id, "Either context must rename the host through User");
      assert.equal(system.name, name + "-system");
    }
    assert.equal(writes.length, 3, "Each submission must send one atomic rename, not two sequential mutations");
    await page.getByRole("button", { name: "Actions for " + single.name, exact: true }).click();
    await page.locator("#machine-menu").getByRole("menuitem", { name: "Rename", exact: true }).click();
    assert.equal(await page.getByLabel("New name").getAttribute("maxlength"), "63", "An unrelated -system suffix must not imply pairing");
    await page.getByLabel("New name").fill("single-renamed");
    await page.locator("#modal-form button[type=submit]").click();
    await page.locator("#modal-form").waitFor({ state: "detached" });
    assert.equal(writes.at(-1).id, single.id);
  } finally {
    await page.unroute("**/console/api/fleet/nodes/*", renameRoute);
    await page.unroute("**/console/api/status", statusRoute);
    await refreshPage(page);
  }
}

// Removing one context of a grouped host must name the one left running.
async function assertHybridUnregister(page, snapshot) {
  const baseNode = { ...snapshot.nodes[0], status: "summary", activeCount: 0, leased: false, disabled: false, controlPending: false, online: true },
    user = { ...baseNode, id: "paired-user", name: "paired-host", hybridId: "pair-1", hybridRole: "user", runAs: "user" },
    system = { ...baseNode, id: "paired-system", name: "paired-host-system", hybridId: "pair-1", hybridRole: "system", runAs: "system" };
  const statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [system, user] } });
  const removeURL = /\/console\/api\/fleet\/nodes\/[^/]+\?stop=true$/;
  const removed = [];
  const removeRoute = (route) => {
    if (route.request().method() !== "DELETE") return route.fallback();
    removed.push(new URL(route.request().url()).pathname.split("/").pop());
    return route.fulfill({ status: 204 });
  };
  await page.route("**/console/api/status", statusRoute);
  await page.route(removeURL, removeRoute);
  await refreshPage(page);
  const openUnregister = async () => {
    await page.getByRole("button", { name: "paired-host", exact: true }).click();
    await page.getByRole("button", { name: "More actions for paired-host", exact: true }).click();
    await page.locator("#machine-menu").getByRole("menuitem", { name: "Unregister", exact: true }).click();
    await page.getByLabel("Type paired-host to confirm").waitFor();
  };
  await openUnregister();
  await page.locator("#modal-form .notice").filter({ hasText: "paired-host-system" }).filter({ hasText: "stays registered and running" }).waitFor();
  await page.getByLabel("Type paired-host to confirm").fill("paired-host");
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#modal-form").waitFor({ state: "detached" });
  assert.deepEqual(removed, [user.id], "Unregistering User must not remove System unless asked");
  removed.length = 0;
  await openUnregister();
  await page.getByLabel("Also unregister paired-host-system").check();
  await page.getByLabel("Type paired-host to confirm").fill("paired-host");
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#modal-form").waitFor({ state: "detached" });
  assert.deepEqual(removed, [user.id, system.id], "The explicit choice removes both contexts");
  await page.unroute(removeURL, removeRoute);
  await page.unroute("**/console/api/status", statusRoute);
  await refreshPage(page);
}

// Playwright can select the headers just before a poll replaces the table.
// Read the whole replacement synchronously, never retry a live layout change.
function measureMachineColumns(headers) {
  if (headers.some(header => !header.isConnected))
    headers = [...document.querySelectorAll(".machine-table thead th")];
  if (!headers.length) throw new Error("Machine table headers are missing");
  return headers.map(header => {
    const { x, width } = header.getBoundingClientRect();
    if (!width) throw new Error(`Machine column ${header.cellIndex} has no width`);
    return { x, width };
  });
}

async function assertRefreshDuringMeasurement(page, baseline) {
  // Force the poll between selection and measurement without waiting for a timer.
  const selected = await page.evaluateHandle(() => [...document.querySelectorAll(".machine-table thead th")]);
  try {
    await page.evaluate(refreshConsole);
    await waitForModule(page, idle);
    assert.ok(await selected.evaluate(headers => headers.length && headers.every(header => !header.isConnected)),
      "The refresh must replace the selected headers");
    assert.deepEqual(await selected.evaluate(measureMachineColumns), baseline,
      "A measurement spanning a refresh must describe the live table");
  } finally {
    await selected.dispose();
  }
}

async function assertMachineRefreshLayout(page, snapshot) {
  const viewport = page.viewportSize(),
    originalPage = await page.evaluate(async () => (await import("/console/static/state.js")).state.page),
    onPage = async (name) => (await import("/console/static/state.js")).state.page === name,
    baseNode = {
      ...snapshot.nodes[0], id: "refresh-layout", name: "refresh-host",
      online: true, disabled: false, controlPending: false, status: "summary",
      activeCount: 0, leased: false, work: undefined, lastActive: undefined,
      updateState: undefined, leaseExpires: undefined,
      connectionRoutes: { direct: 0, turn: 0, relay: 0, unknown: 0 },
      tunnels: { forward: 0, reverse: 0 },
      system: {
        arch: "amd64", logicalCPUs: 8, cpuUsagePercent: 0,
        memoryUsedBytes: 0, memoryTotalBytes: 16 * 2 ** 30,
        disks: [{ path: "work", usedBytes: 0, totalBytes: 128 * 2 ** 30 }],
        gpus: [],
      },
    },
    node = structuredClone(baseNode),
    steady = { ...structuredClone(baseNode), id: "refresh-steady", name: "steady-host" },
    statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [node, steady] } }),
    table = page.locator(".machine-table"),
    columns = () => table.locator("thead th").evaluateAll(measureMachineColumns);
  await page.route("**/console/api/status", statusRoute);
  try {
    for (const gpus of [[], [{ name: "Refresh GPU", kind: "discrete", memoryUsedBytes: 0, memoryTotalBytes: 8 * 2 ** 30 }]]) {
      steady.system.gpus = gpus;
      for (const pageName of ["overview", "machines"]) {
        await page.evaluate((name) => { location.hash = name; }, pageName);
        await waitForModule(page, onPage, pageName);
        for (const width of [1440, 1366, 1024, 768]) {
          await page.setViewportSize({ width, height: 1000 });
          Object.assign(node, structuredClone(baseNode));
          await refreshPage(page);
          const baseline = await columns();
          const headings = table.locator('th .counters > span, th [data-sort="tunnels"]');
          assert.deepEqual(await headings.allInnerTexts(), ["Direct", "Relays", "Tunnels"]);
          const row = table.locator('tr[data-id="refresh-steady"]');
          assert.ok(await row.evaluate(tr => {
            const tunnelWidth = tr.querySelector(".tunnels-column").getBoundingClientRect().width;
            return [...tr.querySelectorAll(".peers-column .counter, .tunnels-column")].every(cell =>
              Math.abs(cell.getBoundingClientRect().width - tunnelWidth) < 1 && getComputedStyle(cell).textAlign === "center");
          }), `${pageName} connection counts must be centered in equal widths at ${width}px`);
          if (gpus.length) {
            for (const selector of [".resource span", "meter"]) {
              const gpu = await row.locator(`.gpu-column ${selector}`).boundingBox(),
                memory = await row.locator(`.memory-column ${selector}`).boundingBox();
              assert.ok(Math.abs(gpu.y - memory.y) < 1 && Math.abs(gpu.width - memory.width) < 1,
                `${pageName} GPU and memory ${selector} must align at ${width}px`);
              if (selector === "meter")
                assert.ok(memory.x - (gpu.x + gpu.width) >= ((await row.boundingBox()).width >= 1200 ? 24 : 16),
                  `${pageName} GPU and memory readings need a clear gap at ${width}px`);
            }
          }
          if (pageName === "machines" && width === 1024 && !gpus.length)
            await assertRefreshDuringMeasurement(page, baseline);
          for (const changes of [
            { activeCount: 123, work: { tasks: 100, exec: 20, transfers: 2, other: 1 } },
            { activeCount: 0, status: "update", updateState: "waiting-idle" },
            { status: "summary", updateState: undefined, leased: true, leaseExpires: new Date(Date.now() + 600000).toISOString() },
            { leased: false, system: undefined, connectionRoutes: undefined, tunnels: undefined },
            { online: false, status: "offline" },
          ]) {
            Object.assign(node, changes);
            await refreshPage(page);
            const current = await columns();
            assert.equal(current.length, baseline.length);
            current.forEach((column, index) => {
              assert.ok(Math.abs(column.x - baseline[index].x) < 1 &&
                Math.abs(column.width - baseline[index].width) < 1,
              `${pageName} column ${index} must not shift on status refresh at ${width}px, GPU column: ${gpus.length > 0}`);
            });
          }
          Object.assign(node, structuredClone(baseNode), {
            system: {
              ...structuredClone(baseNode.system), cpuUsagePercent: 100,
              memoryUsedBytes: 16 * 2 ** 30,
              disks: [{ path: "work", usedBytes: 10000 * 2 ** 30, totalBytes: 10000 * 2 ** 30 }],
            },
          });
          await refreshPage(page);
          assert.deepEqual(await columns(), baseline, "Metric text changes must not resize columns");
          const hot = table.locator('tr[data-id="refresh-layout"]');
          assert.equal(await hot.locator(".disk-column .full .icon").count(), 1, "Full disks have a visible warning symbol");
          assert.equal(await hot.locator(".cpu-column .resource .icon, .memory-column .resource .icon").count(), 0, "High utilization alone is not a disk warning");
          assert.ok(await page.evaluate(() => {
            const cells = document.querySelectorAll(".machine-table td");
            return cells.length > 0 && [...cells].every(cell => cell.scrollWidth <= cell.clientWidth + 1);
          }), "Machine content must stay within its column");
        }
      }
    }
  } finally {
    await page.unroute("**/console/api/status", statusRoute);
    await page.setViewportSize(viewport);
    await page.evaluate((name) => { location.hash = name; }, originalPage);
    await waitForModule(page, onPage, originalPage);
    await refreshPage(page);
  }
}

async function assertMachineVersionLayout(page, snapshot) {
  const viewport = page.viewportSize(),
    shortVersion = "v0.8.3-2-gd2e9b2d-dirty",
    longVersion = shortVersion + '-20261113T041234Z-"quoted"<build>',
    node = {
      ...snapshot.nodes[0], id: "version-layout", name: "vm.fedora", os: "linux",
      online: true, status: "summary", activeCount: 0, leased: false,
      software: { version: shortVersion, arch: "amd64" },
      system: {
        arch: "amd64", logicalCPUs: 6, cpuUsagePercent: 2,
        memoryUsedBytes: 4 * 2 ** 30, memoryTotalBytes: 16 * 2 ** 30,
        disks: [{ path: "work", usedBytes: 28 * 2 ** 30, totalBytes: 128 * 2 ** 30 }],
        gpus: [],
      },
    },
    statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [node] } }),
    table = page.locator(".machine-table"),
    version = table.locator(".machine-version");
  await page.route("**/console/api/status", statusRoute);
  try {
    for (const gpus of [[], [{ name: "Test GPU", kind: "discrete", memoryUsedBytes: 2 ** 30, memoryTotalBytes: 8 * 2 ** 30 }]]) {
      node.system.gpus = gpus;
      for (const width of [1440, 1366]) {
        await page.setViewportSize({ width, height: 1000 });
        node.software.version = shortVersion;
        await refreshPage(page);
        const baseline = await table.locator("table").boundingBox();
        node.software.version = longVersion;
        await refreshPage(page);
        assert.equal(await version.getAttribute("title"), longVersion, "Hover must retain the exact escaped version");
        assert.equal(await version.textContent(), " · " + longVersion, "Ellipsis must not discard the underlying version");
        assert.ok(await version.evaluate((element) =>
          element.scrollWidth > element.clientWidth &&
          getComputedStyle(element).textOverflow === "ellipsis"), "Long versions must be visually ellipsized");
        const expanded = await table.locator("table").boundingBox();
        assert.ok(Math.abs(expanded.width - baseline.width) < 1, "Long versions must not widen the machine table");
        assert.ok(await table.evaluate((element) => element.scrollWidth <= element.clientWidth),
          `Machine table must fit at ${width}px, including the GPU column`);
      }
    }
    await page.getByRole("button", { name: node.name, exact: true }).click();
    assert.equal(await page.locator("dialog dt").filter({ hasText: /^Version$/ }).locator("xpath=following-sibling::dd[1]").textContent(), longVersion);
    await page.getByRole("button", { name: "Close dialog", exact: true }).click();
    for (const width of [1024, 768, 390, 320]) {
      await page.setViewportSize({ width, height: 900 });
      assert.equal(await version.isVisible(), false, "Narrow layouts must keep hiding the version");
      if (width <= 650)
        assert.ok(await table.evaluate((element) => element.scrollWidth <= element.clientWidth), "Stacked machine rows must not overflow");
    }
  } finally {
    await page.unroute("**/console/api/status", statusRoute);
    await page.setViewportSize(viewport);
    await refreshPage(page);
  }
}

async function assertHybridGrouping(page, snapshot) {
  const baseNode = { ...snapshot.nodes[0], status: "summary", activeCount: 0, leased: false, disabled: false, controlPending: false },
    resources = (cpu, used) => ({ ...baseNode.system, cpuUsagePercent: cpu, memoryUsedBytes: used, memoryTotalBytes: 100, disks: [{ path: "work", usedBytes: used, totalBytes: 100 }], gpus: [] }),
    gpu = { name: 'NVIDIA Test <img src=x onerror="alert(1)">', vendor: "NVIDIA", kind: "discrete", usagePercent: 67, memoryTotalBytes: 8 * 2 ** 30, memoryUsedBytes: 2 * 2 ** 30 },
    user = { ...baseNode, id: "paired-user", name: "paired-host", hybridId: "pair-1", hybridRole: "user", runAs: "user", online: false, system: { ...resources(23, 25), gpus: [{ ...gpu, usagePercent: 11, memoryUsedBytes: 0 }] }, connectionRoutes: { direct: 1, turn: 0, relay: 0, unknown: 0 }, tunnels: { forward: 0, reverse: 1 } },
    hidden = [{ ...gpu, name: "Intel Graphics", vendor: "Intel", kind: "integrated", usagePercent: 99, memoryUsedBytes: 7 * 2 ** 30 }, { ...gpu, name: "Parsec Virtual Display Adapter", kind: "virtual" }, { name: "VMware SVGA 3D" }],
    system = { ...baseNode, id: "paired-system", name: "paired-host-system", hybridId: "pair-1", hybridRole: "system", runAs: "system", online: true, system: { ...resources(71, 75), logicalCPUs: 16, gpus: [gpu, ...hidden, { name: "Intel AI Boost", vendor: "Intel", kind: "npu" }] }, connectionRoutes: { direct: 3, turn: 2, relay: 1, unknown: 1 }, tunnels: { forward: 2, reverse: 3 } },
    ordinary = { ...baseNode, id: "ordinary-system", name: "unpaired-system", runAs: "system", online: true, system: { ...resources(50, 50), gpus: [{ name: "Test GPU", kind: "discrete", usagePercent: 99, memoryTotalBytes: 8 * 2 ** 30, memoryUsedBytes: 2 ** 30 }] }, connectionRoutes: { direct: 2, turn: 0, relay: 0, unknown: 0 }, tunnels: { forward: 2, reverse: 0 } };
  const statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [system, user, ordinary] } });
  await page.route("**/console/api/status", statusRoute);
  await refreshPage(page);
  assert.equal(await page.locator("#nav-count").textContent(), "2", "A Hybrid companion must not add a machine to the counter");
  // Hash navigation can finish between the snapshot and table render. Wait for
  // the expected rows rather than reading a transient previous-page table.
  await page.waitForFunction(() => document.querySelectorAll(".machine-table tbody tr").length === 2);
  assert.equal(await page.locator(".machine-table tbody tr").count(), 2);
  assert.equal(await page.getByRole("button", { name: "paired-host-system", exact: true }).count(), 0);
  const row = page.locator(".machine-table tbody tr").filter({ has: page.getByRole("button", { name: "paired-host", exact: true }) });
  assert.equal(await row.getAttribute("data-id"), user.id, "User remains the default even when System is the only online context");
  assert.equal(await row.locator(".status-column .badge").textContent(), "Idle", "Host status must include the online System context while User is selected");
  await assertResourceIcons(page);
  const assertSystemMetrics = async () => {
    assert.equal(await row.locator(".cpu-column meter").getAttribute("value"), "71");
    assert.equal(await row.locator(".cpu-column small").textContent(), "16 cores");
    assert.equal(await row.locator(".memory-column meter").getAttribute("value"), "75");
    assert.equal(await row.locator(".disk-column meter").getAttribute("value"), "75");
    assert.equal(await row.locator(".gpu-column meter").getAttribute("value"), "25", "GPU bar must show loaded dedicated memory, not compute utilization");
    assert.deepEqual(await row.locator(".gpu-usage").evaluateAll((elements) => elements.map((element) => element.title)), [gpu.name, "Intel AI Boost"]);
    assert.ok(!(await row.locator(".gpu-column").textContent()).includes(gpu.name), "GPU names must appear only in hover tooltips");
    assert.ok(!(await row.locator(".gpu-column").textContent()).includes("Intel AI Boost"), "NPU names must appear only in hover tooltips");
    assert.match(await row.locator(".gpu-usage").last().textContent(), /NPU detected/, "Hybrid fallback must retain an NPU without dedicated memory readings");
    assert.equal(await row.locator(".gpu-compute").textContent(), "Compute 67%");
    assert.equal(await row.locator(".gpu-usage small").first().textContent(), "2.0 / 8.0 GiB");
    const gpuBar = await row.locator(".gpu-column meter").boundingBox(),
      memoryBar = await row.locator(".memory-column meter").boundingBox();
    assert.ok(Math.abs(gpuBar.y - memoryBar.y) < 1, "Compute and additional devices must stay below the aligned meters");
    assert.equal(await row.locator(".gpu-column img").count(), 0, "GPU names must be escaped");
    assert.deepEqual(await row.locator(".counter").allTextContents(), ["Direct peers 3", "Relayed peers 3", "Tunnels 5"]);
    assert.equal(await row.locator(".peers-column small").textContent(), "1 unknown route", "An unknown route must not count as direct");
  };
  await assertSystemMetrics();
  delete gpu.usagePercent;
  await refreshPage(page);
  assert.equal(await row.locator(".gpu-column meter").getAttribute("value"), "25", "AMD-style memory-only reports must still show loaded VRAM");
  assert.equal(await row.locator(".gpu-compute").count(), 0);
  gpu.usagePercent = 67;
  await refreshPage(page);
  assert.equal(await row.locator(".machine-menu-button").getAttribute("data-id"), user.id, "Telemetry fallback must not retarget management actions");
  await page.evaluate(refreshConsole, true);
  await assertSystemMetrics();
  assert.equal(await row.getAttribute("data-id"), user.id, "Polling must preserve User selection while displaying System telemetry");
  const sortedIDs = await page.evaluate(async () => {
    const { state } = await import("/console/static/state.js");
    const { sortedMachines, groupedMachines } = await import("/console/static/machines.js");
    const previous = { sort: state.sort, descending: state.descending };
    try {
      return ["cpu", "gpu", "memory", "disk", "peers", "tunnels"].map((sort) => {
        state.sort = sort;
        state.descending = false;
        const ascending = sortedMachines(groupedMachines(state.snapshot.nodes)).map((node) => node.id);
        state.descending = true;
        return { ascending, descending: sortedMachines(groupedMachines(state.snapshot.nodes)).map((node) => node.id) };
      });
    } finally {
      Object.assign(state, previous);
    }
  });
  for (const sorted of sortedIDs) {
    assert.deepEqual(sorted.ascending, [ordinary.id, user.id], "Sorting must use the displayed System telemetry");
    assert.deepEqual(sorted.descending, [user.id, ordinary.id]);
  }
  const userType = "User session, runs while signed in", systemType = "System service, starts at boot",
    assertOnline = (userOnline, systemOnline) => assertInstallIcons(row, [userType + (userOnline ? "" : " · Offline"), systemType + (systemOnline ? "" : " · Offline")]);
  await assertOnline(false, true);
  await assertInstallIcons(page.locator(`.machine-table tr[data-id="${ordinary.id}"]`), [systemType]);
  await selectContext(page, row, "System");
  await assertOnline(false, true);
  assert.equal(await row.getAttribute("data-id"), system.id);
  assert.equal(await row.locator(".status-column .badge").textContent(), "Idle");
  await assertSystemMetrics();
  await refreshPage(page);
  assert.equal(await row.getAttribute("data-id"), system.id, "Polling preserves an explicit context selection");
  await row.getByRole("button", { name: "paired-host", exact: true }).click();
  await page.getByRole("dialog", { name: system.name, exact: true }).waitFor();
  await page.getByRole("heading", { name: "Resources", exact: true }).waitFor();
  assert.equal(await page.getByRole("heading", { name: "GPU/NPU resources", exact: true }).count(), 0, "GPU readings belong in the shared Resources section");
  const resourceGrid = page.locator("#dialog .metadata").first();
  assert.deepEqual(await resourceGrid.locator("dt").allTextContents(), ["CPU utilization", "GPU memory usage", "NPU memory usage", "Memory usage", "Disk usage", "Processor", "Sampled"]);
  const assertGPUAlignment = async () => {
    const cpu = await resourceGrid.locator('meter[aria-label="CPU utilization"]').boundingBox(),
      gpu = await resourceGrid.locator(".gpu-usage meter").boundingBox(),
      memory = await resourceGrid.locator('meter[aria-label="Memory utilization"]').boundingBox();
    assert.ok(cpu && gpu && memory);
    assert.equal(gpu.x, cpu.x, "GPU bars must align with CPU bars");
    assert.equal(gpu.x, memory.x, "GPU bars must align with memory bars");
    assert.equal(gpu.width, cpu.width, "GPU bars must match CPU bar width");
    assert.equal(gpu.width, memory.width, "GPU bars must match memory bar width");
    assert.equal(await resourceGrid.locator(".gpu-usage small").first().evaluate((element) => getComputedStyle(element).fontSize), await resourceGrid.locator("dd > small").first().evaluate((element) => getComputedStyle(element).fontSize));
  };
  await assertGPUAlignment();
  await page.setViewportSize({ width: 390, height: 844 });
  await assertGPUAlignment();
  await page.setViewportSize({ width: 1440, height: 1000 });
  assert.equal(await page.locator("#dialog .gpu-usage meter").getAttribute("value"), "25");
  assert.equal(await page.locator("#dialog .gpu-usage small").first().textContent(), "2.0 GiB of 8.0 GiB");
  assert.deepEqual(await page.locator("#dialog .gpu-usage").evaluateAll((elements) => elements.map((element) => element.title)), [gpu.name, "Intel AI Boost"], "Drawer tooltips must also exclude integrated and virtual adapters");
  assert.ok(!(await page.locator("#dialog").textContent()).includes(gpu.name), "Drawer GPU names must appear only in hover tooltips");
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  await selectContext(page, row, "User");
  assert.equal(await row.getAttribute("data-id"), user.id);
  assert.equal(await page.locator('.stat[data-filter="online"] .stat-value').textContent(), "2", "Online counts hosts, not execution profiles");
  const refresh = () => refreshPage(page);
  for (const context of [user, system]) {
    Object.assign(context, { online: false, status: "update", updateState: "reconnecting" });
  }
  await refresh();
  assert.equal(await row.locator(".status-column small").textContent(), "Reconnecting");
  assert.equal(await row.locator("meter").count(), 0);
  assert.equal(await page.locator('.stat[data-filter="online"] .stat-value').textContent(), "1");
  assert.equal(await page.locator('.stat[data-filter="offline"] .stat-value').textContent(), "0");
  assert.equal(await page.locator('.stat[data-filter="updating"] .stat-value').textContent(), "1");
  await page.locator('.stat[data-filter="updating"]').click();
  await page.locator('[data-action="filter-state"][data-filter="updating"][aria-pressed="true"]').waitFor();
  assert.deepEqual(await page.locator(".machine-table .machine-name").allTextContents(), ["paired-host"]);
  await page.locator('[data-action="filter-state"][data-filter="offline"]').click();
  assert.equal(await row.count(), 0);
  await page.locator('[data-action="filter-state"][data-filter="all"]').click();
  await page.locator('.brand[href="#overview"]').click();
  for (const context of [user, system]) {
    Object.assign(context, { online: true, status: "summary", updateState: undefined });
  }
  for (const updating of [user, system]) {
    const other = updating === user ? system : user;
    other.online = true;
    updating.status = "update";
    updating.updateState = "restarting";
    for (const online of [true, false, true]) {
      updating.online = online;
      await refresh();
      assert.equal(await row.locator(".status-column .badge").textContent(), "Updating", "Restarting either context must not flash Idle during disconnect or reconnect");
      assert.equal(await row.locator(".status-column small").textContent(), "Restarting");
      assert.equal(await row.getAttribute("data-id"), user.id, "Update status must not change the selected action target");
      assert.equal(await page.locator('.stat[data-filter="online"] .stat-value').textContent(), "2", "Restart grace must not alter host online counts");
      const types = [userType, systemType];
      types[updating === user ? 0 : 1] += " · Updating · Restarting";
      await assertInstallIcons(row, types);
    }
    updating.updateState = "startup-refresh-required";
    await refresh();
    assert.equal(await row.locator(".status-column small").textContent(), "Startup refresh required", "Settled software with a retained supervisor must show an actionable blocker rather than Staged");
    // The gateway ends grace on confirmation or expiry. Do not retain stale
    // client-side Updating after normal availability returns.
    updating.status = "offline";
    updating.online = false;
    await refresh();
    assert.equal(await row.locator(".status-column .badge").textContent(), "Idle", "Expired restart grace must restore the online companion's status");
    updating.status = "summary";
    updating.online = true;
    await refresh();
    assert.equal(await row.locator(".status-column .badge").textContent(), "Idle", "Confirmed resumption must restore normal health immediately");
    delete updating.updateState;
  }
  user.online = false;
  system.activeCount = 2;
  system.work = { exec: 2 };
  await refresh();
  assert.equal(await row.locator(".status-column .badge").textContent(), "Busy", "Work in System must remain visible while User is selected");
  assert.match(await row.locator(".status-column small").textContent(), /2 exec sessions/);
  await pageLink(page, "machines");
  await page.locator('[data-action="filter-state"][data-filter="online"]').click();
  assert.equal(await row.count(), 1);
  await page.locator('[data-action="filter-state"][data-filter="offline"]').click();
  assert.equal(await row.count(), 0, "A host with an online context must not appear in Offline");
  await page.locator('[data-action="filter-state"][data-filter="all"]').click();
  await row.getByRole("button", { name: "paired-host", exact: true }).click();
  await page.getByRole("dialog", { name: user.name, exact: true }).waitFor();
  assert.equal(await page.locator("#dialog .badge").first().textContent(), "Offline", "The drawer must retain the selected context's own status");
  assert.equal(await page.locator("#dialog .gpu-usage meter").count(), 0, "Offline drawer must hide GPU usage");
  assert.equal(await page.locator("#dialog .gpu-usage").getAttribute("title"), gpu.name, "Offline drawers must retain GPU model tooltips");
  assert.equal(await page.locator("#dialog .gpu-usage small").textContent(), "8.0 GiB total");
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  system.online = false;
  system.lastSeen = "2026-01-02T00:00:00Z";
  user.lastSeen = "2026-01-01T00:00:00Z";
  await refresh();
  assert.equal(await row.locator(".status-column .badge").textContent(), "Offline");
  assert.equal(await row.locator("meter").count(), 0, "Both offline contexts must leave live resources unknown");
  assert.equal(await row.locator(".gpu-usage").getAttribute("title"), gpu.name, "Offline rows must retain GPU model tooltips");
  assert.deepEqual(await row.locator(".counter").allTextContents(), ["Direct peers –", "Relayed peers –", "Tunnels –"]);
  const seen = await page.evaluate(async (lastSeen) => {
    const { age } = await import("/console/static/ui.js");
    return "Seen " + age(lastSeen).split(" ")[0] + " ago";
  }, system.lastSeen);
  assert.equal(await row.locator(".status-column small").textContent(), seen, "Offline host age uses the most recently seen context");
  await assertOnline(false, false);
  await page.locator('[data-action="filter-state"][data-filter="offline"]').click();
  assert.equal(await row.count(), 1);
  await page.locator('[data-action="filter-state"][data-filter="all"]').click();
  user.online = true;
  await selectContext(page, row, "System");
  await refresh();
  assert.equal(await row.getAttribute("data-id"), system.id, "An offline System selection must not switch to User automatically");
  assert.equal(await row.locator(".status-column .badge").textContent(), "Idle");
  assert.equal(await row.locator("meter").count(), 0, "An explicit offline System selection must not borrow User metrics");
  await assertOnline(true, false);
  system.online = true;
  await selectContext(page, row, "User");
  await refresh();
  assert.equal(await row.locator(".status-column .badge").textContent(), "Busy", "An idle User context must not hide System work");
  assert.equal(await row.locator(".cpu-column meter").getAttribute("value"), "23", "An online User must show its own metrics");
  assert.equal(await row.locator(".gpu-column meter").getAttribute("value"), "0");
  assert.equal(await row.locator(".gpu-usage small").first().textContent(), "0 B / 8.0 GiB");
  assert.equal(await row.locator(".memory-column meter").getAttribute("value"), "25");
  assert.equal(await row.locator(".disk-column meter").getAttribute("value"), "25");
  assert.deepEqual(await row.locator(".counter").allTextContents(), ["Direct peers 1", "Relayed peers 0", "Tunnels 1"]);
  user.online = false;
  await refresh();
  await assertSystemMetrics();
  user.online = true;
  await refresh();
  assert.equal(await row.getAttribute("data-id"), user.id);
  assert.equal(await row.locator(".cpu-column meter").getAttribute("value"), "23", "User reconnection must restore its telemetry automatically");
  assert.equal(await row.locator(".gpu-column meter").getAttribute("value"), "0");
  await assertOnline(true, true);
  await page.locator('.brand[href="#overview"]').click();
  await page.setViewportSize({ width: 390, height: 844 });
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  await page.setViewportSize({ width: 1440, height: 1000 });
  for (const node of [user, system, ordinary]) node.system.gpus = hidden;
  await refresh();
  await page.locator('.machine-table [data-sort="gpu"]').waitFor({ state: "detached" });
  assert.equal(await page.locator('.machine-table [data-sort="gpu"]').count(), 0, "Fleets with only integrated, virtual, or unknown adapters must hide the GPU/NPU column");
  assert.equal(await page.locator(".gpu-column").count(), 0);
  user.disabled = true;
  system.online = false;
  await refresh();
  assert.equal(await row.count(), 0, "Overview must not combine an online disabled context with an offline enabled context");
  user.disabled = false;
  system.disabled = true;
  system.online = true;
  await refresh();
  assert.equal(await row.count(), 1, "An online enabled User keeps its Hybrid host on Overview even with a disabled companion");
  user.online = false;
  ordinary.disabled = true;
  await refresh();
  assert.equal(await page.locator(".machine-table tbody tr").count(), 0);
  await page.getByText("No online enabled machines", { exact: true }).waitFor();
  assert.equal(await page.getByRole("button", { name: "Clear filters", exact: true }).count(), 0, "Overview must not offer irrelevant search controls");
  assert.equal(await page.locator("#nav-count").textContent(), "2", "Overview filtering must not change the fleet count");
  await page.locator('.panel-heading [data-action="filter-machines"][data-filter="all"]').click();
  await page.locator("#machine-search").waitFor();
  assert.equal(await page.locator(".machine-table tbody tr").count(), 2, "All machines must retain hidden offline and disabled hosts");
  await page.locator('.brand[href="#overview"]').click();
  await page.unroute("**/console/api/status", statusRoute);
  await refreshPage(page);
}

async function assertHybridLastWork(page, snapshot) {
  const now = Date.now(),
    hoursAgo = (hours) => new Date(now - hours * 3600000).toISOString(),
    baseNode = { ...snapshot.nodes[0], hybridId: "last-work-pair", status: "summary", online: true, activeCount: 0, leased: false, disabled: false, controlPending: false },
    user = { ...baseNode, id: "last-work-user", name: "last-work-host", hybridRole: "user", runAs: "user", lastSeen: hoursAgo(3), lastActive: hoursAgo(2.5) },
    system = { ...baseNode, id: "last-work-system", name: "last-work-host-system", hybridRole: "system", runAs: "system", lastSeen: hoursAgo(2), lastActive: undefined },
    row = page.locator(".machine-table tbody tr").filter({ has: page.getByRole("button", { name: user.name, exact: true }) }),
    statusURL = "**/console/api/status",
    statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [system, user] } });
  const assertStatus = async (label, details, message) => {
    assert.equal(await row.locator(".status-column .badge").textContent(), label);
    assert.deepEqual(await row.locator(".status-column small").allTextContents(), details, message);
  };
  await page.route(statusURL, statusRoute);
  try {
    await refreshPage(page);
    await assertStatus("Idle", ["Active 2h ago"], "A newer connection must not hide the other context's last work");
    await selectContext(page, row, "System");
    await assertStatus("Idle", ["Active 2h ago"], "Chip selection must not change host-wide last work");
    await row.getByRole("button", { name: user.name, exact: true }).click();
    const drawer = page.getByRole("dialog", { name: system.name, exact: true });
    await drawer.waitFor();
    assert.equal(await drawer.getByText("Last active", { exact: true }).count(), 0, "The drawer must still show only the selected context's work");
    await drawer.getByRole("button", { name: "Close dialog", exact: true }).click();

    user.lastSeen = hoursAgo(0.5);
    system.lastActive = hoursAgo(1.5);
    await pageLink(page, "machines");
    await refreshPage(page);
    await assertStatus("Idle", ["Active 1h ago"], "When both report work, show the newer work timestamp rather than the newer connection");

    system.leased = true;
    system.leaseExpires = new Date(now + 3600000).toISOString();
    await refreshPage(page);
    assert.equal(await row.locator(".status-column .badge").textContent(), "Reserved");
    assert.match(await row.locator(".status-column small").textContent(), /^Until /);

    system.leased = false;
    system.online = false;
    await refreshPage(page);
    await assertStatus("Idle", ["Active 2h ago"], "An offline context must not supply the idle host's last work");

    delete user.lastActive;
    await refreshPage(page);
    await assertStatus("Idle", [], "Leave the detail blank when no online idle context reports last work");
  } finally {
    await page.unroute(statusURL, statusRoute);
    await page.locator('.brand[href="#overview"]').click();
    await refreshPage(page);
  }
}

async function assertAcceleratorPresence(page, snapshot) {
  const npu = { name: "Snapdragon(R) X Plus - X1P42100 - Qualcomm(R) Hexagon(TM) NPU", kind: "npu" },
    baseNode = { ...snapshot.nodes[0], status: "summary", activeCount: 0, leased: false, disabled: false, controlPending: false, online: true },
    surface = { ...baseNode, id: "surface", name: "surface", system: { ...baseNode.system, gpus: [npu] } },
    cpuOnly = { ...baseNode, id: "cpu-only", name: "cpu-only", system: { ...baseNode.system, gpus: [] } };
  const statusRoute = (route) => route.fulfill({ json: { ...snapshot, nodes: [surface, cpuOnly] } });
  await page.route("**/console/api/status", statusRoute);
  await refreshPage(page);
  const row = page.locator('.machine-table tbody tr[data-id="surface"]'),
    device = row.locator(".gpu-usage");
  const assertPresence = async (device) => {
    assert.equal(await device.getAttribute("title"), npu.name);
    assert.match(await device.textContent(), /NPU detected/);
    assert.equal(await device.locator("small").first().textContent(), "Memory unavailable");
    assert.equal(await device.locator("meter").count(), 0, "Missing dedicated memory must not become a zero reading");
  };
  await assertPresence(device);
  assert.equal(await page.locator('.machine-table tbody tr[data-id="cpu-only"] .gpu-usage').count(), 0, "No accelerator must remain distinct from an NPU without metrics");
  await pageLink(page, "machines");
  await assertPresence(device);
  await page.setViewportSize({ width: 390, height: 844 });
  await assertPresence(device);
  assert.ok(await device.isVisible());
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  await page.setViewportSize({ width: 1440, height: 1000 });
  await row.getByRole("button", { name: "surface", exact: true }).click();
  await assertPresence(page.locator("#dialog .gpu-usage"));
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  npu.usagePercent = 54;
  await refreshPage(page);
  await assertPresence(device);
  assert.equal(await device.locator(".gpu-compute").textContent(), "Compute 54%");
  surface.online = false;
  await refreshPage(page);
  await assertPresence(device);
  assert.equal(await device.locator(".gpu-compute").count(), 0, "Offline inventory must not expose cached compute activity");
  await row.getByRole("button", { name: "surface", exact: true }).click();
  await assertPresence(page.locator("#dialog .gpu-usage"));
  assert.equal(await page.locator("dialog .gpu-compute").count(), 0);
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  surface.online = true;
  npu.kind = "discrete";
  await refreshPage(page);
  assert.match(await device.textContent(), /GPU detected/, "Discrete GPUs without memory readings must also remain visible");
  await page.unroute("**/console/api/status", statusRoute);
  await refreshPage(page);
  await page.locator('.brand[href="#overview"]').click();
}

try {
  start(
    [
      "gateway",
      "--listen",
      "127.0.0.1:" + gatewayPort,
      "--data",
      path.join(dir, "gateway"),
    ],
    { CONTROL_SUPERUSER_KEY: superkey },
  );
  await until(async () => {
    try {
      return (await fetch(base + "/healthz")).ok;
    } catch {
      return false;
    }
  }, "Gateway did not start");
  await api("/v1/console/password", "PUT", { password });
  const account = await api("/v1/admin/users", "POST", {
    name: "browser-owner",
  });
  await api("/v1/console/password", "PUT", { password }, account.token);
  const key = await api(
    "/v1/fleet/keys",
    "POST",
    { name: "Fixture worker" },
    account.token,
  );
  const config = path.join(dir, "node.json");
  await writeFile(
    config,
    JSON.stringify({
      name: "browser-worker",
      gateway: base,
      token: key.token,
      dataDir: "node-state",
      workDir: "node-work",
      listen: "127.0.0.1:" + nodePort,
      labels: { zone: "lab", gpu: "none" },
      allow: { "@orchestrator": ["secrets.manage", "events.read"] },
    }),
  );
  start(["node", "--config", config]);
  await until(
    async () =>
      (await api("/v1/nodes", "GET", undefined, account.token)).some(
        (n) => n.name === "browser-worker" && n.online,
      ),
    "Worker did not register",
  );

  browser = await chromium.launch({
    headless: true,
    ...(process.env.CONTROL_CONSOLE_TEST_CHROME
      ? { executablePath: process.env.CONTROL_CONSOLE_TEST_CHROME }
      : {}),
  });
  const context = await browser.newContext({
    viewport: { width: 1440, height: 1000 },
    colorScheme: "dark",
    reducedMotion: "reduce",
  });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  page.on("console", (message) => {
    if (
      message.type() === "error" &&
      message.text().includes("Content Security Policy")
    )
      errors.push(message.text());
  });
  await login(page, "browser-owner");
  await assertFirstPaintTheme(browser);
  await assertAsyncConsoleOwnership(browser);
  await assertAuditRequestOwnership(browser);
  await assertAccessLockFixtures(browser);
  await assertOperatorLockFixtures(browser);
  await assertPageBoundsAndLastUsed();
  await assertNotificationsFromWorker(browser, config);
  await assertNotificationFixtures(browser);
  await assertClearedNotifications(browser);
  await assertDesktopNotifications(browser);
  await assertBrandAssets(page);
  await page
    .getByRole("button", { name: "browser-worker", exact: true })
    .waitFor();
  assert.equal(await page.locator("#operator-nav").isVisible(), false);
  await assertResourceIcons(page, true);
  await assertResourceIcons(page);
  await pageLink(page, "machines");
  await assertResourceIcons(page);
  await assertWorkerSecrets(page);
  await assertGatewayProxySetup(page);
  await page.locator("#machine-search").fill("not-a-real-machine");
  await page.getByText("No matching machines", { exact: true }).waitFor();
  await page.locator("#machine-search").fill("browser-worker");
  const worker = page.getByRole("button", {
      name: "browser-worker",
      exact: true,
    }),
    actions = page.getByRole("button", {
      name: "Actions for browser-worker",
      exact: true,
    }),
    machineMenu = page.getByRole("menu", {
      name: "Actions for browser-worker",
      exact: true,
    });
  await assertDetailsDrawer(page, worker);
  await page.locator(".heading-actions [data-action=add]").click();
  const draft = page.locator("#modal-form input[name=name]");
  await draft.fill("draft-machine");
  await page.mouse.click(10, 100);
  assert.equal(await draft.inputValue(), "draft-machine");
  await draft.fill("");
  const platform = page.locator("#modal-form select[name=os]");
  await platform.selectOption("darwin");
  await page.mouse.click(10, 100);
  assert.equal(await platform.inputValue(), "darwin");
  await platform.selectOption("linux");
  await page.mouse.click(10, 100);
  assert.equal(await page.locator("#dialog").isVisible(), false, "Reverting all fields restores backdrop dismissal");
  let machineMutations = 0;
  page.on("request", (request) => {
    if (
      request.url().includes("/console/api/fleet/nodes/") &&
      !request.url().endsWith("/startup") &&
      request.method() !== "GET"
    )
      machineMutations++;
  });
  await worker.click({ button: "right" });
  await machineMenu.waitFor();
  await page.keyboard.press("Escape");
  // Some browsers fire contextmenu while the secondary button is still down.
  // Releasing that opening press must not light-dismiss the new menu.
  const workerBox = await worker.boundingBox();
  await page.mouse.move(
    workerBox.x + workerBox.width / 2,
    workerBox.y + workerBox.height / 2,
  );
  await page.mouse.down({ button: "right" });
  await worker.dispatchEvent("contextmenu", {
    clientX: workerBox.x + workerBox.width / 2,
    clientY: workerBox.y + workerBox.height / 2,
    button: 2,
  });
  await machineMenu.waitFor();
  await page.mouse.up({ button: "right" });
  await page.evaluate(() => new Promise(requestAnimationFrame));
  assert.equal(
    await machineMenu.isVisible(),
    true,
    "Releasing the right button dismissed the menu",
  );
  const registered = (await api("/v1/nodes", "GET", undefined, account.token))[0];
  assert.deepEqual(await machineMenu.getByRole("menuitem").allTextContents(), [
    "View details",
    "Rename",
    "Secrets",
    ...(registered.runAs === "user" || (registered.runAs === "system" && !registered.hybridId && ["linux", "darwin"].includes(registered.os)) ? ["Startup context"] : []),
    "Gateway proxy",
    "Disable",
    "Unregister",
  ]);
  const highlightedActions = () =>
    machineMenu.getByRole("menuitem").evaluateAll((items) =>
      items
        .filter((item) => getComputedStyle(item).backgroundColor !== "rgba(0, 0, 0, 0)")
        .map((item) => item.textContent),
    );
  await machineMenu
    .getByRole("menuitem", { name: "Rename", exact: true })
    .hover();
  assert.deepEqual(
    await highlightedActions(),
    ["Rename"],
    "Mouse hover should not leave View details highlighted",
  );
  await page.keyboard.press("End");
  assert.deepEqual(
    await highlightedActions(),
    ["Unregister"],
    "Keyboard focus should be the only highlighted action",
  );
  await machineMenu
    .getByRole("menuitem", { name: "Disable", exact: true })
    .hover();
  assert.deepEqual(
    await highlightedActions(),
    ["Disable"],
    "Pointer movement should clear the old keyboard highlight",
  );
  await page.keyboard.press("Home");
  assert.equal(await page.locator("#dialog").isVisible(), false);
  assert.equal(
    await machineMenu
      .getByRole("menuitem", { name: "Wake", exact: true })
      .count(),
    0,
  );
  // Polling replaces the table but must preserve the open menu and its focus.
  await page.evaluate(refreshConsole, true);
  assert.equal(await machineMenu.isVisible(), true);
  assert.equal(await actions.getAttribute("aria-expanded"), "true");
  await page.keyboard.press("Escape");
  assert.equal(
    await worker.evaluate((element) => element === document.activeElement),
    true,
  );
  await worker.press("Shift+F10");
  await page.keyboard.press("End");
  await page.keyboard.press("Enter");
  await page.getByLabel("Type browser-worker to confirm").waitFor();
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  assert.equal(
    machineMutations,
    0,
    "Opening or cancelling a menu action mutated the machine",
  );
  await actions.click();
  await machineMenu.waitFor();
  await actions.click();
  assert.equal(
    await machineMenu.isVisible(),
    false,
    "The actions button should toggle the menu closed",
  );
  await actions.click();
  await machineMenu
    .getByRole("menuitem", { name: "Disable", exact: true })
    .click();
  await page
    .getByRole("button", { name: "Disable machine", exact: true })
    .click();
  await page
    .locator(".machine-table")
    .getByText("Disabled", { exact: true })
    .waitFor();
  await actions.click();
  await machineMenu
    .getByRole("menuitem", { name: "Enable", exact: true })
    .click();
  await page
    .getByRole("button", { name: "Enable machine", exact: true })
    .click();
  await page
    .locator(".machine-table")
    .getByText("Disabled", { exact: true })
    .waitFor({ state: "hidden" });
  assert.equal(
    machineMutations,
    2,
    "Lifecycle actions should each submit once",
  );
  await worker.click({ button: "right" });
  await page.keyboard.press("ArrowDown");
  await page.keyboard.press("Enter");
  await page
    .getByRole("dialog", { name: "Rename browser-worker", exact: true })
    .waitFor();
  await page.locator("#modal-form input[name=name]").fill("renamed-worker");
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#dialog").waitFor({ state: "hidden" });
  await page.locator("#machine-search").fill("renamed-worker");
  await page
    .getByRole("button", { name: "renamed-worker", exact: true })
    .waitFor();
  await assertOwnerLabels(page, account.token);
  await assertDrawerRefresh(page, account.token);
  await assertBackgroundTabLoad(page.context(), account.token);

  await pageLink(page, "keys");
  await page.getByRole("button", { name: "Create key", exact: false }).click();
  await page
    .locator("#modal-form input[name=name]")
    .fill('Browser-created key <img src=x onerror="alert(1)">');
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#secret-value").waitFor();
  assert.match(await page.locator("#secret-value").textContent(), /^ctl_/);
  await page.getByRole("button", { name: "Done", exact: true }).click();
  await page
    .getByText('Browser-created key <img src=x onerror="alert(1)">', {
      exact: true,
    })
    .waitFor();
  assert.equal(
    await page.locator("img").count(),
    0,
    "Untrusted key name was interpreted as markup",
  );
  const keyRow = page.locator("tr").filter({ hasText: "Browser-created key" });
  await keyAction(page, keyRow, "Revoke");
  await page.locator("#modal-form button[type=submit]").click();
  await keyRow.getByText("Revoked", { exact: true }).waitFor();
  await keyAction(page, keyRow, "Rename");
  await page
    .locator("#modal-form input[name=name]")
    .fill("Renamed browser key");
  await page.locator("#modal-form button[type=submit]").click();
  await page.getByText("Renamed browser key", { exact: true }).waitFor();
  await assertAccessLockGateway(page);

  // The rename above is attributed to this browser login in the audit log.
  await pageLink(page, "activity");
  const renamed = page.locator("tr").filter({ hasText: "Renamed key" });
  await renamed.getByText("Renamed browser key", { exact: true }).waitFor();
  await renamed.getByText("browser-owner", { exact: true }).waitFor();

  await pageLink(page, "invitations");
  await page.getByText("No invitations yet", { exact: true }).waitFor();
  assert.equal(await page.locator("[data-action=add]:visible").count(), 1, "Invitations must offer Add machine once");
  await page.locator(".heading-actions [data-action=add]").click();
  await page.locator("#modal-form button[type=submit]").click();
  await page
    .locator("#modal-form .form-error")
    .filter({ hasText: "publish a bundle" })
    .waitFor();
  await page.locator("#modal-form [data-action=close]").click();

  // Direct is the only available connection, so there is no choice to present.
  await page.locator(".heading-actions [data-action=add]").click();
  assert.equal(await page.locator('#modal-form select[name="connection"]').count(), 0);
  assert.equal(await page.locator("#proxy-worker-field").count(), 0);
  await page.locator("#modal-form [data-action=close]").click();
  for (const readiness of ["offline", "stale", "ready"]) {
    await page.evaluate(async (readiness) => {
      const { state } = await import("/console/static/state.js");
      const { addMachine } = await import("/console/static/invitations.js");
      const n = state.snapshot.nodes.find((entry) => entry.name === "renamed-worker");
      n.proxyEndpoints = [{ url: "http://10.0.0.5:3128", state: readiness }];
      addMachine();
      n.proxyEndpoints = [];
    }, readiness);
    assert.equal(await page.locator('#modal-form select[name="connection"]').count(), readiness === "ready" ? 1 : 0);
    if (readiness === "ready") {
      await page.locator('#modal-form select[name="connection"]').selectOption("proxy");
      await page.locator("#proxy-worker-field").waitFor();
      assert.equal(await page.locator('#modal-form select[name="proxyUrl"]').inputValue(), "http://10.0.0.5:3128");
    }
    await page.locator("#modal-form [data-action=close]").click();
  }
  assert.equal((await api("/v1/fleet/installations", "GET", undefined, account.token)).length, 0,
    "Opening connection choices must not create an invitation");

  const os = await publishInstallers();
  const groupedInvitations = await page.evaluate(async () => {
    const { groupInvitations } = await import("/console/static/invitations.js");
    const shared = { expiresAt: new Date(Date.now() + 60000).toISOString() };
    return groupInvitations([
      { ...shared, id: "system-first", name: "paired-system", hybridId: "pair", hybridRole: "system", redeemedId: "system-node" },
      { ...shared, id: "plain", name: "unrelated" },
      { ...shared, id: "plain-system", name: "unrelated-system" },
      { ...shared, id: "user-second", name: "paired", hybridId: "pair", hybridRole: "user" },
      { ...shared, id: "complete-system", name: "complete-system", hybridId: "complete", hybridRole: "system", redeemedId: "complete-system-node" },
      { ...shared, id: "complete-user", name: "complete", hybridId: "complete", hybridRole: "user", redeemedId: "complete-user-node" },
    ]).map((i) => ({ id: i.id, name: i.name, redeemedId: i.redeemedId || "", startup: i.serviceMode || "" }));
  });
  assert.deepEqual(groupedInvitations, [
    { id: "user-second", name: "paired", redeemedId: "", startup: "hybrid" },
    { id: "plain", name: "unrelated", redeemedId: "", startup: "" },
    { id: "plain-system", name: "unrelated-system", redeemedId: "", startup: "" },
    { id: "complete-user", name: "complete", redeemedId: "complete-user-node", startup: "hybrid" },
  ], "Grouping must use pair metadata, prefer User regardless of ordering, and wait for both redemptions");
  await page.locator(".heading-actions [data-action=add]").click();
  await page
    .locator("#modal-form input[name=name]")
    .fill("pending-browser-worker");
  await page
    .locator("#modal-form select[name=os]")
    .locator("xpath=preceding-sibling::button[1]")
    .click();
  await page.locator(`[role=option][data-value="${os}"]`).click();
  assert.equal(
    await page.locator("#modal-form select[name=os]").inputValue(),
    os,
  );
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#secret-value").waitFor();
  assert.match(
    await page.locator("#secret-value").textContent(),
    /\/install\//,
  );
  await page.getByRole("button", { name: "Done", exact: true }).click();
  await page.getByText("pending-browser-worker", { exact: true }).waitFor();
  await page.locator(".heading-actions [data-action=add]").click();
  await page
    .locator("#modal-form input[name=name]")
    .fill("pending-browser-worker");
  await page
    .locator("#modal-form select[name=os]")
    .locator("xpath=preceding-sibling::button[1]")
    .click();
  await page.locator(`[role=option][data-value="${os}"]`).click();
  assert.equal(
    await page.locator("#modal-form select[name=os]").inputValue(),
    os,
  );
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#force-confirm").check();
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#secret-value").waitFor();
  await page.getByRole("button", { name: "Done", exact: true }).click();
  await page
    .locator("tr")
    .filter({ hasText: "pending-browser-worker" })
    .getByText("Revoked", { exact: true })
    .waitFor();
  const pending = page
    .locator("tr")
    .filter({ hasText: "pending-browser-worker" })
    .filter({ has: page.getByText("Pending", { exact: true }) });
  await pending.getByRole("button", { name: "Revoke", exact: true }).click();
  await page.locator("#modal-form button[type=submit]").click();

  // Clear standalone history first, then exercise real Hybrid pair creation,
  // pair-level revocation, grouped counts, cancellation, and durable clearing.
  await page.getByRole("button", { name: "Clear history", exact: true }).click();
  await page.locator("#modal-form button[type=submit]").click();
  await page.getByText("No invitations yet", { exact: true }).waitFor();
  const hybridRequest = { name: "browser-hybrid", os, gateway: base, serviceMode: "hybrid" };
  for (let attempt = 0; attempt < 2; attempt++) {
    const link = await api("/v1/fleet/installations", "POST", hybridRequest, account.token);
    await page.locator(".heading-actions [data-action=refresh]").click();
    const row = page.locator("tr").filter({ hasText: "browser-hybrid" })
      .filter({ has: page.getByText("Pending", { exact: true }) });
    await row.getByText("Hybrid", { exact: true }).waitFor();
    assert.equal(await row.count(), 1, "Hybrid invitation must occupy one row");
    assert.equal(await page.getByText("browser-hybrid-system", { exact: true }).count(), 0);
    await row.getByRole("button", { name: "Revoke", exact: true }).click();
    await page.locator("#modal-form button[type=submit]").click();
    await until(async () => {
      const invitations = await api("/v1/fleet/installations", "GET", undefined, account.token);
      const pair = invitations.filter((i) => i.hybridId === link.hybridId);
      return pair.length === 2 && pair.every((i) => i.revoked);
    }, "Grouped revoke did not revoke both Hybrid invitations");
  }
  await api("/v1/fleet/installations", "POST", { ...hybridRequest, name: "pending-hybrid" }, account.token);
  await page.locator(".heading-actions [data-action=refresh]").click();
  await page.getByText("pending-hybrid", { exact: true }).waitFor();
  assert.equal(await page.locator("tr").filter({ hasText: "browser-hybrid" }).count(), 2,
    "Same-name attempts must remain separate rows");
  await page.getByRole("button", { name: "Clear history", exact: true }).click();
  await page.getByText("Clear 2 invitations from this list.", { exact: false }).waitFor();
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  assert.equal((await api("/v1/fleet/installations", "GET", undefined, account.token)).length, 6);
  await page.getByRole("button", { name: "Clear history", exact: true }).click();
  await page.locator("#modal-form button[type=submit]").click();
  await page.getByText("browser-hybrid", { exact: true }).first().waitFor({ state: "hidden" });
  await page.getByText("pending-hybrid", { exact: true }).waitFor();
  const remainingInvitations = await api("/v1/fleet/installations", "GET", undefined, account.token);
  assert.equal(remainingInvitations.length, 2);
  assert.ok(remainingInvitations.every((i) => !i.revoked && i.hybridId));
  await page.reload();
  await page.getByText("pending-hybrid", { exact: true }).waitFor();
  assert.equal(await page.getByText("browser-hybrid", { exact: true }).count(), 0,
    "Cleared Hybrid history returned after refresh");

  await page.locator('a[href="#overview"]').first().click();
  await page.waitForFunction(
    () =>
      document
        .querySelector('.brand[href="#overview"]')
        .getAttribute("aria-current") === "page",
  );
  await page
    .getByRole("button", { name: "renamed-worker", exact: true })
    .waitFor();

  // Overview always shows the fleet, even after searching the Machines page.
  await pageLink(page, "machines");
  await page.locator("#machine-search").fill("no-matches");
  await page.locator('.brand[href="#overview"]').click();
  await page
    .getByRole("button", { name: "renamed-worker", exact: true })
    .waitFor();
  await page.locator('.stat[data-filter="offline"]').click();
  await page.getByText("No matching machines", { exact: true }).waitFor();
  assert.equal(
    await page
      .locator('[data-action="filter-state"][aria-pressed="true"]')
      .getAttribute("data-filter"),
    "offline",
  );
  await page
    .getByRole("button", { name: "Clear filters", exact: true })
    .click();
  assert.equal(
    await page
      .locator('[data-action="filter-state"][aria-pressed="true"]')
      .getAttribute("data-filter"),
    "all",
  );
  await page
    .getByRole("button", { name: "renamed-worker", exact: true })
    .waitFor();
  await page.locator('.brand[href="#overview"]').click();
  await page.locator(".gateway-card").waitFor();

  // A failed read must flag the cached view instead of presenting it as current.
  await page.route("**/console/api/status", (route) => route.abort());
  await page.locator(".heading-actions [data-action=refresh]").click();
  await page.locator("#stale-banner").waitFor({ state: "visible" });
  await page.unroute("**/console/api/status");
  await page.locator(".heading-actions [data-action=refresh]").click();
  await page.locator("#stale-banner").waitFor({ state: "hidden" });

  // Exercise table density with explicitly synthetic records, including long
  // names and missing metrics. Only this browser's read response is replaced.
  const snapshot = await api("/v1/status", "GET", undefined, account.token);
  await assertAuxiliaryRefreshTimestamp(page, snapshot);
  await assertOverviewFullFleet(page, snapshot);
  await assertOverviewSummary(page, snapshot);
  await assertCustomMachineOrder(page, snapshot);
  await assertMachineRefreshLayout(page, snapshot);
  await assertMachineVersionLayout(page, snapshot);
  const fixtureNames = [
    "build-linux-01",
    "design-mac",
    "render-windows",
    "staging-linux",
    "test-runner-with-a-long-routing-name",
    "workstation",
  ];
  const visualSnapshot = {
    ...snapshot,
    nodes: fixtureNames.map((name, i) => ({
      ...snapshot.nodes[0],
      id: "visual-fixture-" + i,
      name,
      os: ["linux", "darwin", "windows"][i % 3],
      runAs: i === 5 ? undefined : i % 2 === 0 ? "system" : "user",
      online: i !== 3,
      wakeVia: i === 3 ? "build-linux-01" : undefined,
      status: i === 3 ? "offline" : "summary",
      activeCount: i === 2 ? 3 : 0,
      disabled: i === 4,
      leased: false,
      software: { version: "v0.8.2", arch: "arm64" },
      system: {
        arch: "arm64",
        cpuUsagePercent: i === 5 ? undefined : [12, 4, 87, 0, 2][i],
        memoryTotalBytes: 32 * 1024 ** 3,
        memoryUsedBytes: (i + 3) * 1024 ** 3,
      },
    })),
  };
  await page.route("**/console/api/status", (route) =>
    route.fulfill({ json: visualSnapshot }),
  );
  await page.locator(".heading-actions [data-action=refresh]").click();
  await page
    .getByRole("button", { name: "build-linux-01", exact: true })
    .waitFor();
  await page.locator("#toast").waitFor({ state: "hidden" });
  assert.equal(await page.locator(".machine-table tbody tr").count(), 4, "Overview must hide offline and disabled machines");
  assert.equal(await page.getByRole("button", { name: "staging-linux", exact: true }).count(), 0);
  assert.equal(await page.getByRole("button", { name: "test-runner-with-a-long-routing-name", exact: true }).count(), 0);
  assert.equal(await page.locator('.stat[data-filter="online"] .stat-value').textContent(), "5", "Overview summary counts must retain the full fleet");
  assert.equal(await page.locator('.stat[data-filter="offline"] .stat-value').textContent(), "1");
  await page.locator('.panel-heading [data-action="filter-machines"][data-filter="all"]').click();
  await page.locator("#machine-search").waitFor();
  assert.equal(await page.locator(".machine-table tbody tr").count(), 6, "All machines must include offline and disabled machines");
  const visualRow = (name) => page.locator(".machine-table tbody tr").filter({ hasText: name });
  const platformMark = (name) => visualRow(name).locator(".os-icon svg").evaluate((svg) => svg.innerHTML),
    marks = await Promise.all(["build-linux-01", "design-mac"].map(platformMark));
  assert.notEqual(marks[0], marks[1], "Platforms must have their own marks");
  await assertInstallIcons(visualRow("build-linux-01"), ["System service, starts at boot"]);
  await assertInstallIcons(visualRow("design-mac"), ["User session, runs while signed in"]);
  await assertInstallIcons(visualRow("workstation"), []);
  await page.locator('[data-action="sort"][data-sort="cpu"]').click();
  assert.equal(
    await page.locator(".machine-name").first().textContent(),
    "render-windows",
  );
  const cpuHeader = page.locator('.machine-table th:has([data-sort="cpu"])');
  assert.equal(await cpuHeader.getAttribute("aria-sort"), "descending");
  assert.ok(await cpuHeader.locator(".sorted .down svg").isVisible());
  await page.locator('[data-action="sort"][data-sort="cpu"]').click();
  assert.equal(await cpuHeader.getAttribute("aria-sort"), "ascending");
  assert.ok(await cpuHeader.locator(".sorted .up svg").isVisible());
  assert.equal(
    await page.locator(".machine-name").first().textContent(),
    "test-runner-with-a-long-routing-name",
  );
  assert.equal(
    await page.locator(".machine-name").last().textContent(),
    "workstation",
  );
  await page.locator('[data-action="sort"][data-sort="name"]').click();
  const offline = page.getByRole("button", {
    name: "staging-linux",
    exact: true,
  });
  await offline.dispatchEvent("contextmenu", { clientX: 1438, clientY: 998 });
  await page.getByRole("menuitem", { name: "Wake", exact: true }).waitFor();
  const menuBox = await page.locator("#machine-menu").boundingBox();
  assert.ok(
    menuBox.x >= 8 &&
      menuBox.y >= 8 &&
      menuBox.x + menuBox.width <= 1432 &&
      menuBox.y + menuBox.height <= 992,
    "Context menu extends beyond the viewport",
  );
  await page.keyboard.press("Escape");
  await page
    .getByRole("button", {
      name: "Actions for test-runner-with-a-long-routing-name",
      exact: true,
    })
    .click();
  await page.getByRole("menuitem", { name: "Enable", exact: true }).waitFor();
  await page.locator("#page-title").click();
  assert.equal(await page.locator("#machine-menu").isVisible(), false);
  await page.locator('.brand[href="#overview"]').click();
  if (process.env.CONTROL_CONSOLE_SCREENSHOTS) {
    await mkdir(process.env.CONTROL_CONSOLE_SCREENSHOTS, { recursive: true });
    await page.screenshot({
      path: path.join(
        process.env.CONTROL_CONSOLE_SCREENSHOTS,
        "overview-dark.png",
      ),
      fullPage: true,
    });
  }
  await page.locator("#account-button").click();
  await page.locator('#account-menu [data-theme-choice="light"]').click();
  assert.equal(await page.locator("html").getAttribute("data-theme"), "light");
  await assertResourceIcons(page, true);
  await assertResourceIcons(page);
  await page.keyboard.press("Escape");
  await page.locator("#account-menu").waitFor({ state: "hidden" });
  if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
    await page.screenshot({
      path: path.join(
        process.env.CONTROL_CONSOLE_SCREENSHOTS,
        "overview-light.png",
      ),
      fullPage: true,
    });
  for (const width of [320, 768, 1024]) {
    await page.setViewportSize({ width, height: 900 });
    assert.ok(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
      `Page overflows at ${width}px`,
    );
  }
  await page.setViewportSize({ width: 390, height: 844 });
  await page
    .getByRole("button", { name: "Actions for build-linux-01", exact: true })
    .click();
  await page
    .getByRole("menuitem", { name: "View details", exact: true })
    .click();
  await page.locator("dialog.machine-drawer").waitFor();
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  assert.equal(await page.locator(".profile").isVisible(), true);
  assert.equal(
    await page.locator(".machine-table .cpu-column").first().isVisible(),
    true,
  );
  await page.evaluate(
    () =>
      new Promise((resolve) =>
        requestAnimationFrame(() => requestAnimationFrame(resolve)),
      ),
  );
  assert.ok(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
    "Mobile page overflows horizontally",
  );
  if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
    await page.screenshot({
      path: path.join(
        process.env.CONTROL_CONSOLE_SCREENSHOTS,
        "overview-mobile.png",
      ),
      fullPage: true,
    });
  await page
    .getByRole("button", { name: "build-linux-01", exact: true })
    .click();
  await page.getByText("CPU utilization", { exact: true }).waitFor();
  await page.getByText("Memory usage", { exact: true }).waitFor();
  assert.equal(await page.locator("dialog.machine-drawer").isVisible(), true);
  if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
    await page.screenshot({
      path: path.join(
        process.env.CONTROL_CONSOLE_SCREENSHOTS,
        "machine-mobile.png",
      ),
      fullPage: true,
    });
  await page.getByRole("button", { name: "Close dialog", exact: true }).click();
  await page.unroute("**/console/api/status");
  await page.setViewportSize({ width: 1440, height: 1000 });
  const mutationsBeforeStartup = machineMutations;
  await pageLink(page, "machines");
  await assertStartupCommands(page, snapshot);
  await page.locator('.brand[href="#overview"]').click();
  await assertHybridGrouping(page, snapshot);
  await assertHybridLastWork(page, snapshot);
  await assertAcceleratorPresence(page, snapshot);
  await assertProxyChips(page, snapshot);
  await assertProxyChoicesRecoverInOpenForm(page, snapshot);
  assert.equal(machineMutations, mutationsBeforeStartup, "Preparing startup commands must not mutate machine lifecycle policy");
  await assertHybridRename(page, snapshot);
  await assertHybridUnregister(page, snapshot);

  await page.locator("#account-button").click();
  await page.locator('#account-menu a[href="#account"]').click();
  await assertBackgrounds(page);
  await assertProfilePicture(page);
  await page
    .locator("#account-form input[name=currentPassword]")
    .fill(password);
  await page
    .locator("#account-form input[name=password]")
    .fill("new isolated browser password");
  await page
    .locator("#account-form input[name=confirm]")
    .fill("new isolated browser password");
  await assertAccountRefreshRecovery(page);
  await page.locator("#account-form button[type=submit]").click();
  await page.locator("#login").waitFor({ state: "visible" });
  assert.equal(await page.locator("html").getAttribute("data-appearance"), null);
  await login(page, "browser-owner", "new isolated browser password");
  assert.equal(await page.locator("html").getAttribute("data-appearance"), "prism");
  await pageLink(page, "keys");
  const originalKey = page.locator("tr").filter({hasText: "Fleet account key"});
  await keyAction(page, originalKey, "Rename");
  await page.locator("#modal-form input[name=name]").fill("Owner laptop");
  await submitModal(page);
  const ownerKey = page.locator("tr").filter({hasText: "Owner laptop"});
  await keyAction(page, ownerKey, "Revoke");
  await submitModal(page);
  await keyAction(page, ownerKey, "Reactivate");
  await page.getByText(/Every copy of the original secret/).waitFor();
  await submitModal(page);
  await ownerKey.getByText("Active", {exact: true}).waitFor();
  await keyAction(page, ownerKey, "Revoke");
  await submitModal(page);
  await keyAction(page, ownerKey, "Remove");
  await submitModal(page);
  await ownerKey.waitFor({state: "detached"});
  await page.getByRole("button", {name: "Issue account key", exact:true}).click();
  await submitModal(page);
  await page.getByRole("dialog", {name: "Save your fleet account key"}).waitFor();
  await page.getByRole("button", {name: "Done", exact:true}).click();
  await originalKey.getByText("Active", {exact:true}).waitFor();
  await page.locator("#account-button").click();
  await page.locator("#account-menu [data-action=logout]").click();
  await page.locator("#modal-form button[type=submit]").click();
  await page.locator("#login").waitFor({ state: "visible" });
  if (process.env.CONTROL_CONSOLE_SCREENSHOTS)
    await page.screenshot({
      path: path.join(process.env.CONTROL_CONSOLE_SCREENSHOTS, "login.png"),
      fullPage: true,
    });

  await login(page, "admin");
  await pageLink(page, "users");
  assert.equal(await page.locator("html").getAttribute("data-appearance"), "simple",
    "The operator does not inherit the fleet owner's theme");
  assert.equal(await page.locator(".content-scroll").evaluate((el) => getComputedStyle(el).backgroundImage), "none",
    "The operator does not inherit the fleet owner's background");
  assert.equal(await page.getByText("legacy", { exact: true }).count(), 0, "An unused operator fleet is not an account");
  const ownerRow = page.locator("tbody tr").filter({ has: page.getByText("browser-owner", { exact: true }) });
  await ownerRow.getByRole("button", { name: "Make administrator", exact: true }).click();
  await submitModal(page);
  await ownerRow.getByText("Administrator", { exact: true }).waitFor();
  // An administrator account keeps its own fleet and gains the gateway pages.
  const adminContext = await page.context().browser().newContext();
  try {
    const admin = await adminContext.newPage();
    await login(admin, "browser-owner", "new isolated browser password");
    await pageLink(admin, "users");
    assert.equal(await admin.locator("#menu-role").textContent(), "Administrator");
    const own = admin.locator("tbody tr").filter({ has: admin.getByText("browser-owner", { exact: true }) });
    await own.getByText("Your account", { exact: true }).waitFor();
    assert.equal(await own.getByRole("button").count(), 0, "An administrator must not lock themselves out");
    await assertAccountPictures(page, admin);
    await pageLink(admin, "updates");
    await admin.locator("#deployment-details").waitFor();
    await pageLink(admin, "activity");
    await admin.getByRole("columnheader", { name: "Fleet", exact: true }).waitFor();
    // Withdrawing the role hides the pages after the next sign-in or reload.
    await ownerRow.getByRole("button", { name: "Remove administrator", exact: true }).click();
    await submitModal(page);
    await ownerRow.getByRole("button", { name: "Make administrator", exact: true }).waitFor();
    await admin.reload();
    await admin.locator("#app").waitFor({ state: "visible" });
    assert.equal(await admin.locator("#operator-nav").isVisible(), false);
    assert.equal(await admin.locator("#menu-role").textContent(), "Fleet owner");
  } finally {
    await adminContext.close();
  }
  await pageLink(page, "updates");
  await page.locator("#deployment-details summary").click();
  await refreshPage(page);
  assert.equal(await page.locator("#deployment-details").evaluate((element) => element.open), true, "Polling must not close open deployment details");
  // Global update status includes workers outside the operator's snapshot.
  // Identical progress can mean either a live reservation or a parked peer.
  const admissions = await page.evaluate(async () => {
    const { renderUpdates } = await import("/console/static/accounts.js");
    const host = document.createElement("div");
    host.innerHTML = renderUpdates({
      nodes: { connected: { paused: true }, parked: { paused: true }, restarting: { paused: true }, resumed: {} },
      nodeProgress: { connected: "waiting-proxy", parked: "waiting-proxy", restarting: "restarting", resumed: "applied" },
      nodeAdmission: { connected: "paused", parked: "unknown", restarting: "paused", resumed: "open" },
    });
    return [...host.querySelectorAll("tbody tr[data-node]")].map((row) => row.cells[3].textContent);
  });
  assert.deepEqual(admissions, ["Paused", "Unknown", "Paused", "Open"]);
  const updates = await page.evaluate(async () => {
    const { renderUpdates } = await import("/console/static/accounts.js");
    const host = document.createElement("div");
    const data = {
      deployment: { id: "old", phase: "complete", manifest: { version: "v1" }, inFlight: ["vm"] },
      nodes: { vm: { state: "restarting" } },
      nodeNames: { vm: "vm.fedora-system" },
      offlineCommitDeadlines: { vm: "2026-12-17T03:30:00Z" },
      publicationBlocker: "unresolved node update commits: vm",
    };
    host.innerHTML = renderUpdates(data);
    const blocked = host.querySelector(".update-alert")?.textContent;
    host.innerHTML = renderUpdates({
      ...data, publicationBlocker: "",
      deployment: { ...data.deployment, inFlight: [], recoveryPending: { vm: { target: { version: "v1" } } } },
    });
    const recovery = host.querySelector("tbody")?.textContent;
    const cleared = !host.querySelector(".update-alert");
    host.innerHTML = renderUpdates({ nodes: {}, releaseFailure: { error: "Invalid <img> signature" } });
    return { blocked, recovery, cleared, error: host.querySelector(".update-alert")?.textContent, unsafe: !!host.querySelector("img") };
  });
  assert.match(updates.blocked, /New releases are blocked.*vm\.fedora-system.*stays offline/);
  assert.match(updates.recovery, /^Recovery pending 1vm.*Recovery pending for v1/);
  assert.ok(updates.cleared);
  assert.match(updates.error, /Invalid <img> signature/);
  assert.equal(updates.unsafe, false);
  assert.deepEqual(errors, []);
  console.log(
    "Console browser smoke passed: login, fleet isolation, search, machine context menus, confirmed lifecycle actions, rename, owner labels, escaped keys, enrollment commands, confirmed invitation replacement, access lock and allowances, orchestrator keys, stale views, themes, mobile layout, notifications, clearing and retention, desktop notifications, password change, logout, and operator pages.",
  );
} catch (error) {
  console.error(logs.join(""));
  if (browser) {
    for (const context of browser.contexts()) {
      for (const page of context.pages()) {
        console.error(await page.locator("body").innerText());
        await page.screenshot({
          path: path.join(dir, "failure.png"),
          fullPage: true,
        });
      }
    }
  }
  throw error;
} finally {
  if (browser) await browser.close();
  for (const { child } of processes.reverse()) child.kill("SIGTERM");
  await Promise.all(
    processes.map(async ({ child, exited }) => {
      const timer = setTimeout(() => child.kill("SIGKILL"), 10000);
      try {
        await exited;
      } finally {
        clearTimeout(timer);
      }
    }),
  );
  // Leave isolated state for failure inspection, never delete broad temp paths.
  console.log("Fixture state: " + dir);
}
