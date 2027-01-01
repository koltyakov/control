"""Prepare a separate, loopback-only BloodDesk 3.5.1 CLI source tree."""

import shutil
import sys
from pathlib import Path

source, target = map(Path, sys.argv[1:])
target.mkdir()
for directory in ("src", "native"):
    shutil.copytree(source / directory, target / directory)
for name in ("LICENSE", "package.blood", "package.lock"):
    if (source / name).exists():
        shutil.copyfile(source / name, target / name)


def replace(file, old, new):
    path = target / file
    text = path.read_text(encoding="utf-8")
    if text.count(old) != 1:
        sys.exit(f"Unexpected {file}, use the BloodDesk v3.5.1 sources")
    path.write_text(text.replace(old, new), encoding="utf-8")


for platform in ("linux", "win32", "macos"):
    replace("package.blood", f'"native/gui_{platform}.c", "native/viewer_{platform}.c"',
            '"native/cli_stubs.c"')
for platform in ("posix", "win32"):
    replace(f"native/platform_{platform}.c", "htonl(INADDR_ANY)", "htonl(INADDR_LOOPBACK)")

# Never substitute an empty XWayland root for a denied or missing capture.
replace("native/platform_posix.c",
        "if (try_start_wayland_portal() && bd_portal_screen_size(out_w, out_h) == 0) return 0;",
        "return try_start_wayland_portal() ? bd_portal_screen_size(out_w, out_h) : -1;")
# Ask for this session only, without reading or saving a restore token.
replace("native/portal_wayland.c", "    init_token_path();", "    P.token_path[0] = 0;")
replace("native/portal_wayland.c", 'req_dev, "persist_mode", "u", (uint32_t)2u',
        'req_dev, "persist_mode", "u", (uint32_t)0u')
replace("native/portal_wayland.c", 'm, "{sv}", "persist_mode", "u", (uint32_t)2u',
        'm, "{sv}", "persist_mode", "u", (uint32_t)0u')

# Stock CLI versions must reject our flag before starting a public listener.
replace("src/main.blood", 'let known = ["--port", "--fps",',
        'let known = ["--control-loopback", "--port", "--fps",')
replace("src/net.blood", """    let sz = blooddesk.platform.DeskPlatform.screen_size()?
    let addr = std.sys.SocketAddr.unspecified(port)""",
        """    let sz = blooddesk.platform.DeskPlatform.screen_size()?
    let addr = match resolve_socket_addr("127.0.0.1:$port") {
        .Some(sa) => sa
        .None => fail blooddesk.platform.PlatformError.CaptureFailed { code: -1 }
    }""")
replace("src/net.blood", "sz.width, sz.height, pair_code, qr_svg)",
        'sz.width, sz.height, "", "")')
replace("src/web.blood", "if (typeof RTCPeerConnection === 'undefined' || qualMode === 0) {",
        "if (true) { // Control carries video over the WebSocket")
replace("src/web.blood", "<title>BloodDesk", '<meta name="control-blooddesk" content="1"><title>BloodDesk')
