"""Prepare a separate, loopback-only BloodDesk 4.1.0 CLI source tree."""

import shutil
import sys
from pathlib import Path

source, target = map(Path, sys.argv[1:])
if 'version: "4.1.0"' not in (source / "package.blood").read_text(encoding="utf-8"):
    sys.exit("Use the BloodDesk v4.1.0 sources")
target.mkdir()
for directory in ("src", "native"):
    shutil.copytree(source / directory, target / directory)
(target / "assets").mkdir()
shutil.copyfile(source / "assets/blooddesk.ico", target / "assets/blooddesk.ico")
for name in ("LICENSE", "package.blood", "package.lock"):
    if (source / name).exists():
        shutil.copyfile(source / name, target / name)


def replace(file, old, new, count=1):
    path = target / file
    text = path.read_text(encoding="utf-8")
    if text.count(old) != count:
        sys.exit(f"Unexpected {file}, use the BloodDesk v4.1.0 sources")
    path.write_text(text.replace(old, new), encoding="utf-8")


for platform in ("linux", "win32", "macos"):
    replace("package.blood", f'"native/gui_{platform}.c", "native/viewer_{platform}.c"',
            '"native/cli_stubs.c"')
# Match the console subsystem used by upstream's scripts/build-cli.ps1.
replace("package.blood", '            ld_flags: ["-Wl,/SUBSYSTEM:WINDOWS"]\n', "")
for platform in ("posix", "win32", "macos"):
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
# Accept only the fresh host PIN, even if the desktop has a saved password.
replace("src/main.blood", "            blooddesk.platform.DeskPlatform.load_password_hash()",
        '            ""')
replace("src/net.blood", """    let sz = blooddesk.platform.DeskPlatform.screen_size()?
    let addr = std.sys.SocketAddr.unspecified(port)""",
        """    let sz = blooddesk.platform.DeskPlatform.screen_size()?
    let addr = match resolve_socket_addr("127.0.0.1:$port") {
        .Some(sa) => sa
        .None => fail blooddesk.platform.PlatformError.CaptureFailed { code: -1 }
    }""")
# v4 already omits pairing data from the public viewer.
if 'viewer_html(device_id_label, sz.width, sz.height, "", "")' not in (
        target / "src/net.blood").read_text(encoding="utf-8"):
    sys.exit("Expected a viewer without pairing data")
replace("src/web.blood", "if (typeof RTCPeerConnection === 'undefined' || qualMode === 0) {",
        "if (true) { // Control carries video over the WebSocket")
replace("src/web.blood", "no_clipboard: false, no_files: false, takeover: true",
        "no_clipboard: true, no_files: true, takeover: false", count=2)
replace("src/web.blood", "<title>BloodDesk", '<meta name="control-blooddesk" content="4"><title>BloodDesk')
