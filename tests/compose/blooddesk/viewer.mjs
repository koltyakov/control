import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { chromium } from '../../console/node_modules/playwright/index.mjs';

const url = new URL(readFileSync(0, 'utf8').trim());
assert.equal(url.hostname, '127.0.0.1');
assert.match(process.argv[2], /^127\.0\.0\.1:\d+$/);
const manual = process.env.BLOODDESK_INTERACTIVE === '1';
const browser = await chromium.launch({
    channel: 'chrome', headless: !manual, chromiumSandbox: true,
    // Route this origin through Docker's random published loopback port.
    args: [`--host-resolver-rules=MAP ${url.host} ${process.argv[2]}`],
});
try {
    const page = await browser.newPage({ viewport: { width: 800, height: 600 } });
    const sockets = [];
    const received = [], sent = [];
    page.on('websocket', socket => {
        sockets.push(socket.url());
        // Record only kinds, flags and sizes. Media and input must be encrypted.
        const record = list => ({ payload }) => list.push([payload[4], payload[5], payload.length]);
        socket.on('framereceived', record(received));
        socket.on('framesent', record(sent));
    });
    await page.goto(url.href);
    assert.equal(await page.locator('meta[name=control-blooddesk]').getAttribute('content'), '4');
    const waitForColor = channel => page.waitForFunction(index => {
        const canvas = document.querySelector('#screen');
        const pixel = canvas.getContext('2d').getImageData(200, 200, 1, 1).data;
        return pixel[index] > 180 && pixel[1 - index] < 80 && pixel[2] < 80;
    }, channel, { timeout: manual ? 90000 : 15000 });
    await waitForColor(0);
    if (manual) {
        console.log('Click the red terminal, type test and press Enter within 90 seconds.');
    } else {
        await page.locator('#screen').click();
        await page.keyboard.type('test');
        await page.keyboard.press('Enter');
    }
    await waitForColor(1);
    assert.deepEqual(sockets, [`ws://${url.host}/ws`]);
    assert.deepEqual(received.slice(0, 2), [[3, 1, 81], [5, 1, 16]]);
    assert.deepEqual(sent[0], [4, 2, 112]);
    for (const packets of [received.slice(2), sent.slice(1)]) {
        assert.ok(packets.length && packets.every(([kind, flags]) => kind === 15 && flags === 1));
    }
    console.log(`Chrome ${browser.version()} exchanged encrypted BloodDesk v4 frames`);
} finally {
    await browser.close();
}
