import assert from 'node:assert/strict';
import { chromium } from '../../console/node_modules/playwright/index.mjs';

const url = new URL(process.argv[2]);
assert.equal(url.hostname, '127.0.0.1');
const manual = process.env.BLOODDESK_INTERACTIVE === '1';
const browser = await chromium.launch({ channel: 'chrome', headless: !manual, chromiumSandbox: true });
try {
    const page = await browser.newPage({ viewport: { width: 800, height: 600 } });
    // Exercise the stock viewer's WebSocket fallback, even if the browser
    // happens to have a direct route to the worker's media address.
    await page.addInitScript(() => {
        Object.defineProperty(window, 'RTCPeerConnection', { value: undefined });
    });
    const sockets = [];
    const codecs = new Set();
    page.on('websocket', socket => {
        sockets.push(socket.url());
        // BloodDesk 3.5.1 puts the packet kind at byte 4 of its binary header.
        socket.on('framereceived', ({ payload }) => {
            if (!Buffer.isBuffer(payload)) return;
            if (payload[4] === 14) codecs.add('H.264');
            if (payload[4] === 12) codecs.add('JPEG');
        });
    });
    await page.goto(url.href);
    await page.fill('#pinInput', '482917');
    await page.click('#connectBtn');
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
    assert.ok(codecs.size, 'No WebSocket video packets');
    console.log(`Chrome ${browser.version()} received ${[...codecs].join(', ')} over WebSocket`);
} finally {
    await browser.close();
}
