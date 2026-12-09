# CSQTT Windows launcher

This distribution contains a modified CSQTT client, based on the user's supplied
`csqtt-2.5.0.7z` archive and the amurcanov/csqtt project.
Upstream: https://github.com/amurcanov/csqtt
Copyright 2026 amurcanov and upstream contributors.
CSQTT source is subject to PolyForm Noncommercial License 1.0.0 in LICENSE.
The upstream Cargo manifest's Unlicense identifier does not replace the supplied
repository license. Preserve the repository license when redistributing.

Modifications: explicit authenticated HTTP CONNECT for TURN/TCP/TLS and VK API,
proxy-only bootstrap DNS over HTTPS, rejection of TURN/UDP in proxy mode,
worker-count renegotiation on established streams after reconnect,
native Windows launcher, DPAPI profile storage, and local SOCKS5/HTTP proxies.

The packet proxy uses the WireGuard Go netstack package (MIT) and gVisor
(Apache 2.0); it does not establish a WireGuard connection.
The Windows TUN helper bundles the official signed Wintun 0.14.1 AMD64 DLL
from https://www.wintun.net/. The build verifies the vendor archive SHA-256
before copying the DLL next to packet-proxy.exe; the archive license is added
to THIRD_PARTY_NOTICES.txt when present.
The desktop shell is built with Wails v2 and Svelte/TypeScript; the existing Rust CSQTT core and Go packet proxy are packaged as companion binaries.
Third-party copyright and license texts are provided in licenses/.

The UI includes Nunito Sans, Copyright 2016 The Nunito Sans Project Authors,
under the SIL Open Font License 1.1, provided in assets/fonts/OFL.txt.

No proxy passwords, CSQTT server credentials or personal profiles are included
in the portable archive. Saved profiles reside outside this distribution in
the current Windows user's LocalAppData directory.


## Desktop shell attribution

The Wails v2 / Svelte / TypeScript desktop shell is based on
[but-rr/acad-csqtt v1.4.1](https://github.com/but-rr/acad-csqtt/tree/v1.4.1).
The shell has been modified for this distribution to add Administrator/Client
connection roles and a graphical editable DNS override. Preserve this attribution,
the upstream LICENSE and the third-party notices when redistributing.
