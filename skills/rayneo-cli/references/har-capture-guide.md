# Capturing a RayNeo `.har` Token Safely (iOS & Android)

Using a `.har` (HTTP Archive) capture lets `rayneo` reuse your mobile App's active `xtcl-access-token` and client device headers **without** calling SMS login (`POST /identify/quickLogin`) or token renewal (`POST /authapi/token/refresh`), keeping your phone App logged in seamlessly.

---

## Essential Capture Requirements

Before starting any capture tool, verify these four rules:

1. **Target host**: `xr-api-p.rayneo.cn` (or wildcard `*.rayneo.cn` / `xr-api-*.rayneo.com`).
2. **Capture at VPN/TUN level, not through the system Wi-Fi proxy**: the RayNeo App is built with Flutter, and its one-day lifelog (全天智记) API traffic uses Dart's `dart:io` HTTP client, which ignores the iOS/Android system proxy settings. A Wi-Fi manual proxy will only show native SDK telemetry (Umeng, Bugly, Amap, etc.) and zero `xr-api-p.rayneo.cn` requests. Use a VPN/TUN-based capture tool such as Loon, Reqable **Collaborative mode + Enhanced mode**, or Stream/Proxyman VPN capture.
3. **HTTPS MITM decryption MUST be enabled** for `xr-api-p.rayneo.cn` with the tool's root CA certificate installed and trusted on the device. Without HTTPS decryption, the `.har` only records encrypted TLS `CONNECT` tunnels and will not contain the `xtcl-access-token` header.
4. **Export format**: Standard **HAR (`.har`)** JSON — not proprietary `.loon`, `.reqable`, or `.chls` session files.

---

## iOS Capture Steps

### Option A: Loon (Recommended, verified by the author)

1. In **Loon → MITM**, generate and install Loon's CA certificate, then enable full trust under **Settings → General → About → Certificate Trust Settings**.
2. Add `xr-api-p.rayneo.cn` (or `xr-api-*.rayneo.cn`, `xr-api-*.rayneo.com`) to MITM **Hostname** and turn on **MITM**.
3. Enable **HTTP Catcher (抓包)** in Loon.
4. Open the **RayNeo App → 全天智记** and pull to refresh (triggers `GET /lifelog/api/v1/count` or `GET /lifelog/api/v3/events` with HTTP `200`).
5. Stop **HTTP Catcher**, open the capture record, tap the share/export icon in the top-right corner, and export as **HAR (`.har`)**.

### Option B: Reqable (Collaborative mode + Enhanced mode)

> **Do NOT use Reqable's iOS Standalone mode for this App.** Reqable's own iOS FAQ states that Flutter applications cannot be captured in Standalone mode; the RayNeo API client is Flutter/Dart and bypasses the system proxy. You must pair with Reqable Desktop and enable **Enhanced mode** (TUN/VPN).

1. Install **Reqable** on iOS and on a desktop computer on the same Wi-Fi LAN, then connect them via **Collaborative mode** (scan the QR code from the desktop app).
2. Complete **Certificate Setup** on the phone (using the paired desktop's CA synced by Reqable):
   - Install the configuration profile in **Settings → General → VPN & Device Management**.
   - Enable full trust in **Settings → General → About → Certificate Trust Settings**.
3. In the iOS app, enable **Enhanced mode** (TUN/VPN — a key icon appears next to the title), and make sure **Record mode** is **VPN** rather than **Proxy**.
4. Ensure HTTPS decryption is enabled for `*.rayneo.cn` / `*.rayneo.com` (`xr-api-p.rayneo.cn`).
5. Start recording on desktop, open the **RayNeo App** (雷鸟 AR / RayNeo AI), go to **全天智记 (Lifelog)**, and pull down to refresh so at least one `https://xr-api-p.rayneo.cn/lifelog/...` request completes with HTTP `200`.
6. Stop recording immediately (1–5 requests are plenty) and return to the desktop app.
7. Filter by `xr-api-p.rayneo.cn`, select the captured requests (or the session), choose **Export → HAR (`.har`)**, and transfer `capture.har` to the computer running `rayneo`.

### Option C: Stream or Proxyman (iOS)

> Use their VPN/TUN-based on-device capture, not a system Wi-Fi proxy.

1. Install and trust the MITM CA certificate in iOS Settings (both Profile installation and Certificate Trust Settings).
2. Enable VPN/TUN capture and add `xr-api-p.rayneo.cn` to HTTPS sniffing / SSL Proxying domains.
3. Start capture → pull to refresh **全天智记** in the RayNeo App → stop capture → **Export HAR (`.har`)**.

---

## Android Capture Steps

### Option A: Reqable (Collaborative mode + Enhanced mode)

> **Do NOT use a desktop Wi-Fi proxy / manual HTTP proxy** to capture the RayNeo App: it is Flutter-based and Dart's HTTP client ignores the Android system proxy, so a Wi-Fi proxy only sees native SDK telemetry. Also note that Flutter on Android validates certificates against the **system CA store**, not user-installed CAs: a user CA is not enough — the proxy CA must be system-trusted (rooted device / Magisk module, or use Reqable's guided certificate flow).

1. Start **Reqable** on desktop and connect the Android **Reqable** app via **Collaborative mode** (or use Reqable's on-device VPN capture).
2. Enable **Enhanced mode** (TUN/VPN) and make sure traffic is recorded in **VPN** mode rather than **Proxy** mode.
3. Complete CA installation on the phone; for Flutter/Dart traffic the CA must be in the system trust store (see note above).
4. Open the **RayNeo App → 全天智记** and pull to refresh so at least one `https://xr-api-p.rayneo.cn/lifelog/...` request completes with HTTP `200`.
5. Stop capture, filter by `xr-api-p.rayneo.cn`, then export the requests/session as **HAR (`.har`)** and copy `capture.har` to your computer.

### Option B: On-Device VPN Capture (Reqable / HttpCanary)

1. Install **Reqable** or **HttpCanary** on Android, enable its **VPN capture** (not a Wi-Fi proxy), and configure the CA certificate.
   - For this Flutter App, the CA must be system-trusted (root/Magisk); a user-installed CA will fail TLS verification.
2. Filter target app to the **RayNeo App** (or domain `xr-api-p.rayneo.cn`).
3. Start capture → refresh **全天智记** in the RayNeo App → stop capture.
4. Export the session as **`.har`** and copy `capture.har` to your computer.

---

## Importing, Verifying & Cleaning Up

### 1. Preview & Import into `rayneo`

```bash
# Optional: inspect extracted metadata without writing config.json
rayneo har ./capture.har -dry-run

# Import token + safe device headers and verify online with a read-only count call
rayneo har ./capture.har -verify
```

What `rayneo har` does automatically:
- Scans all `.har` entries targeting `rayneo`, ignores `/authapi/token/refresh` request headers (which carry a `refreshToken` rather than an `access_token`), skips tokens that later received `401`, and selects the freshest valid `xtcl-access-token`.
- Saves credentials to `~/.config/rayneo-cli/config.json` with `0600` permissions, clears `refresh_token`, and sets `no_refresh: true` so `rayneo` never invalidates your phone session.

### 2. Security Hygiene (Delete `.har` Immediately)

A raw `.har` archive contains live authentication headers, device identifiers, and full API response bodies captured during recording.

1. **Delete the `.har` file right after import**:
   ```bash
   rm -f ./capture.har
   ```
   Also remove copies from `~/Downloads`, Trash, or chat/transfer history.
2. **Never commit or share `.har` files**: Never attach `.har` captures or `~/.config/rayneo-cli/config.json` to Git commits, pull requests, or GitHub Issues.
3. **When token expires (~2 hours)**: `xtcl-access-token` typically expires after about 2 hours (or when the phone App rotates its own token). When `rayneo` returns `401 Authentication failed`, repeat the 15-second capture above and run `rayneo har ./capture.har -verify`.
