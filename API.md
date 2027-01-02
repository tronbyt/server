# Tronbyt Server API v0 Reference

Base URL: `http://<server>:8000`

## Authentication

All API endpoints require authentication via Bearer token or `key` query parameter:

```
Authorization: Bearer <api-key>
```
or
```
?key=<api-key>
```

User API keys grant access to all devices owned by the user; per-device API keys are scoped to a single device. High-privilege endpoints such as `POST /v0/devices/{id}/ota` require a **User API key** passed via the `Authorization: Bearer` header (device API keys and `?key=` query parameters are rejected).

---

## Custom Apps

### Upload or Replace a Starlark App

```
PUT /v0/apps/{appID}
Authorization: Bearer <user-api-key>
Content-Type: text/plain; charset=utf-8
```

Send the raw contents of one UTF-8 `.star` file (up to 1 MiB). Use 1–128 ASCII letters, digits, underscores or hyphens for `appID`. Omit the `.star` extension.

```bash
curl -X PUT "http://<server>:8000/v0/apps/clock" \
  -H "Authorization: Bearer $USER_API_KEY" \
  -H "Content-Type: text/plain; charset=utf-8" \
  --data-binary @clock.star
```

The server checks Starlark syntax and saves the source in your custom apps. Uploading does not run the app or install it on a device. Repeating the request atomically replaces the source used by existing installations on their next render.

An existing upload must contain only `{appID}.star` and, after rendering, Pixlet’s optional `.starcache` directory. If the web UI generated a `{appID}.webp` preview, the API returns `409 Conflict` and leaves both files unchanged. Avoid uploading the same app through the web UI and API concurrently.

**Responses:**
- `201 Created` or `200 OK` (replacement) — `{"appID":"clock","source":"custom"}`
- `400 Bad Request` — Invalid app ID, empty source, invalid UTF-8 or invalid Starlark syntax
- `401 Unauthorized` — Missing or invalid Bearer token, or `?key=` supplied
- `403 Forbidden` — Device API key, cross-site browser request, or custom apps blocked for this user
- `409 Conflict` — The existing upload has a different filename or additional files
- `413 Request Entity Too Large` — Source exceeds 1 MiB
- `415 Unsupported Media Type` — Missing or invalid `Content-Type`, or a charset other than UTF-8

---

## Devices

### List Devices

```
GET /v0/devices
```

Returns all devices accessible to the authenticated API key.

**Response:**
```json
{
  "devices": [
    {
      "id": "gen1",
      "type": "gen1",
      "displayName": "My Tronbyt",
      "notes": "",
      "intervalSec": 30,
      "brightness": 100,
      "volume": 100,
      "muted": false,
      "isMuted": false,
      "nightMode": {
        "enabled": false,
        "app": "",
        "startTime": "",
        "endTime": "",
        "brightness": 0,
        "mute": false,
        "volume": 20,
        "schedule": {}
      },
      "dimMode": {
        "enabled": false,
        "startTime": null,
        "brightness": null,
        "mute": false,
        "volume": null,
        "schedule": {}
      },
      "pinnedApp": null,
      "interstitial": {
        "enabled": false,
        "app": null
      },
      "lastSeen": "2024-01-01T00:00:00Z",
      "info": {
        "firmwareVersion": "1.7.4",
        "firmwareType": "ESP32",
        "protocolVersion": 1,
        "macAddress": "aa:bb:cc:dd:ee:ff"
      },
      "firmware": {
        "otaSupported": true,
        "installedVersion": "v1.7.4",
        "latestVersion": "v1.7.5",
        "updateAvailable": true,
        "latestBetaVersion": "v1.8.0-beta.1",
        "betaUpdateAvailable": true,
        "betaReleaseUrl": "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.8.0-beta.1",
        "pendingUpdate": false,
        "releaseUrl": "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5"
      },
      "autoDim": false
    }
  ]
}
```

### Get Device

```
GET /v0/devices/{id}
```

Returns details for a specific device.

### Update Device

```
PATCH /v0/devices/{id}
Content-Type: application/json
```

Update device settings. All fields are optional.

**Request:**
```json
{
  "brightness": 80,
  "volume": 80,
  "muted": false,
  "intervalSec": 60,
  "nightModeEnabled": true,
  "nightModeApp": "clock",
  "nightModeBrightness": 10,
  "nightModeMute": false,
  "nightModeVolume": 20,
  "nightModeStartTime": "22:00",
  "nightModeEndTime": "07:00",
  "dimModeStartTime": "20:00",
  "dimModeBrightness": 30,
  "dimModeMute": false,
  "dimModeVolume": 50,
  "pinnedApp": "weather",
  "dimModeSchedule": {
    "start": { "kind": "sunset", "offset": 30, "notBefore": "17:00" },
    "end": { "kind": "night_end" },
    "weekendEnd": { "kind": "time", "time": "08:00" }
  }
}
```

**Response:** Updated device payload (same shape as GET).

#### Night and dim mode schedules

`nightModeSchedule` and `dimModeSchedule` set a mode's start, end and weekend end to sunrise or sunset as well as a fixed time. Each boundary is optional; an unset start or end uses `nightModeStartTime`/`nightModeEndTime` (or `dimModeStartTime`), and dim mode's end defaults to `night_end`, ending when night mode ends. The schedule replaces the mode's previous one. Setting `nightModeStartTime`, `nightModeEndTime` or `dimModeStartTime` replaces a sunrise or sunset boundary with that time.

| Field | Meaning |
|---|---|
| `kind` | `time`, `sunrise`, `sunset`, or `night_end` (dim mode's end or weekend end only) |
| `time` | `"HH:MM"` for `time` |
| `offset` | Minutes after (positive) or before (negative) sunrise or sunset, up to ±240 |
| `notBefore` / `notAfter` | Optional `"HH:MM"` limits for sunrise or sunset, e.g. never dim before 17:00 in winter |

`weekendEnd` applies on Saturday and Sunday mornings. Sunrise and sunset use the device's location, which must be set. The device payload returns each mode's `schedule` in the same shape, and `nextChangeAt`, the next time the mode turns on or off, when it is enabled.

### Reboot Device

```
POST /v0/devices/{id}/reboot
```

Sends a reboot command to the device via WebSocket. Returns immediately; the device reboots asynchronously.

**Response:** `200 OK` — `"Reboot command sent."`

### Get Cached Firmware Release Notes

```
GET /v0/devices/{id}/firmware/release_notes?version=v1.7.5
```

Returns locally cached release notes for a firmware version available to the device. Reads from the server's local cache only (never makes outbound GitHub requests). If `version` is omitted, defaults to the latest stable version cached for this device.

**Response (`200 OK`):**
```json
{
  "version": "v1.7.5",
  "name": "v1.7.5",
  "body": "Release notes markdown (capped at 16 KiB)",
  "url": "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5"
}
```

### Trigger OTA Firmware Update

```
POST /v0/devices/{id}/ota
Authorization: Bearer <user-api-key>
Content-Type: application/json
```

Queues an Over-The-Air (OTA) firmware update from the server's cached official firmware releases and notifies the device via WebSocket (`{"ota_url": "..."}`) or HTTP response header (`Tronbyt-OTA-URL: ...`).

Supported on all OTA-capable devices:
- ESP32 devices (`Tidbyt Gen 1`, `Tidbyt Gen 2`, `Tronbyt S3`, `MatrixPortal S3`, `Waveshare S3`, etc.) running firmware v1.4.6 or newer.
- Raspberry Pi devices running Tronberry (`Raspberry Pi`, `Raspberry Pi Wide`, `Raspberry Pi Square`).

**Security requirements:**
- Requires a **User API key** via the `Authorization: Bearer` header (Device API keys return `403`, `?key=` query parameters return `401`).
- Only server-cached official semver release binaries are permitted. Custom binary (`firmware_file`) uploads are only available through the authenticated Web UI (`POST /devices/{id}/ota`).
- The OTA download URL is derived exclusively from the device's configured server URL (`info.imageUrl` / `img_url`), never from request `Host` or `X-Forwarded-*` headers.
- Enforces a per-device cooldown (5 minutes) and prevents queuing duplicate pending updates.

**Request (optional — empty body or `{}` defaults to latest stable version):**
```json
{
  "version": "v1.7.5",
  "force": false
}
```

| Field | Required | Description |
|-------|----------|-------------|
| `version` | No | Semver release tag (e.g. `"v1.7.5"` for ESP32 or `"v0.2.0"` for Tronberry). Defaults to the latest stable version cached for this device type. Non-semver tags (such as `"alpha"`) are rejected. |
| `force` | No | If `false` (default), rejects target versions older than or equal to the device's currently installed version (`409 Conflict`). Set to `true` to allow downgrades or reinstalls of cached semver releases. |

**Responses:**
- `202 Accepted` — `{"status":"queued","device":"gen1","version":"v1.7.5"}`
- `400 Bad Request` — Invalid JSON, unknown fields, or invalid/non-semver version
- `401 Unauthorized` — Missing/invalid token or `?key=` query parameter used
- `403 Forbidden` — Device API key used instead of a User API key, or cross-site browser request blocked
- `404 Not Found` — Device not found, or requested firmware binary is not cached for this device
- `409 Conflict` — An OTA update is already pending, or target version is not newer than installed (without `"force": true`)
- `413 Request Entity Too Large` — Request body exceeds 4 KiB
- `415 Unsupported Media Type` — Non-JSON `Content-Type`
- `422 Unprocessable Entity` — Device is not OTA-capable or has no reachable server URL configured
- `429 Too Many Requests` — Per-device OTA cooldown is active (`Retry-After` header set)

### Update Firmware Settings

```
POST /v0/devices/{id}/update_firmware_settings
Content-Type: application/json
```

Update low-level firmware settings. All fields are optional.

**Request:**
```json
{
  "skipDisplayVersion": true,
  "skipBootAnimation": true,
  "preferIPv6": false,
  "apMode": false,
  "swapColors": false,
  "colorOrder": "rgb",
  "disableTouch": false,
  "touchBeep": false,
  "startupSound": true,
  "wifiPowerSave": 0,
  "imageUrl": "http://example.com/image.webp",
  "hostname": "tronbyt.local",
  "sntpServer": "pool.ntp.org",
  "syslogAddr": "192.168.1.100:514"
}
```

`colorOrder` is one of `rgb`, `rbg`, `grb`, `gbr`, `brg`, `bgr` (case-insensitive; stored and sent lower-case). It requires firmware with `COLOR_ORDER` support; older firmware ignores it.

`disableTouch` and `touchBeep` only apply to the Tidbyt Gen2. `touchBeep` plays a short tone on the built-in speaker when the touch button is used and takes effect immediately; it requires firmware with touch beep support, older firmware ignores it. `startupSound` controls whether the startup jingle is played on boot.

**Response:** `200 OK` — `"Firmware settings updated."`

### Trigger Sound

```
POST /v0/devices/{id}/sound
Content-Type: application/json
```

Triggers a notification sound to play immediately on the device (via WebSocket if connected, or queued as pending for the next HTTP poll).

**Request:**
```json
{
  "sound": "chime"
}
```

Or with an app sound:
```json
{
  "app_id": "nfl_scores",
  "sound": "touchdown.mp3"
}
```

Or with an audio URL:
```json
{
  "url": "https://example.com/sound.mp3"
}
```

Or raw piezo tone string for piezo devices:
```json
{
  "sound": "523:120,659:120,784:220"
}
```

| Field | Required | Description |
|-------|----------|-------------|
| `sound` | No* | Sound identifier: default sound name (`chime`, `ding`, `bell`, `pop`, `alert`, `tron`), app sound (`app:<app_id>:<filename>` or just filename when `app_id` is supplied), custom uploaded sound filename, full audio URL, or piezo frequency:duration tone string. |
| `app_id` | No | App identifier for resolving app-specific sounds. |
| `url` | No* | Alias for `sound` when passing an audio URL. |

*Either `sound` or `url` must be provided.

Based on the device's audio capability (`piezo` or `full`):
- `piezo` devices receive the frequency:duration tone string. Default sounds and app sounds with matching keywords (`ding`, `chime`, `bell`, `pop`, `alert`, `tron`, `bit`) map to tuned buzzer tones, with a pleasant 2-tone chime fallback for other app sounds.
- `full` devices receive the full audio stream URL (resolved against `/sounds/{appId}/{filename}` or external URL).
- `none` devices reject sound playback (returns `400 Bad Request` with "Device audio capability is disabled or none").
- Muted devices reject sound playback (returns `409 Conflict` with "Device is muted").
- If the requested sound cannot be resolved or is not playable on the device, returns `400 Bad Request` with "Sound not found or not playable on this device".

**Response:** `200 OK` — `{"status":"ok","device":"...","sound":"...","payload":"..."}`

---

## Installations (Apps)

### List Installations

```
GET /v0/devices/{id}/installations
```

Returns all app installations on a device.

**Response:**
```json
{
  "installations": [
    {
      "id": "my-clock",
      "appID": "clock",
      "enabled": true,
      "pinned": false,
      "pushed": false,
      "renderIntervalMin": 0,
      "displayTimeSec": 30,
      "lastRenderAt": 1704067200,
      "isInactive": false,

      "startTime": "09:00",
      "endTime": "17:00",
      "days": ["monday", "wednesday", "friday"],

      "useCustomRecurrence": false,
      "recurrenceType": "",
      "recurrenceInterval": 0,
      "recurrencePattern": null,
      "recurrenceStartDate": null,
      "recurrenceEndDate": null,

      "autoPin": false,
      "colorFilter": null,
      "showFullAnimation": null,
      "notificationSound": "chime",
      "notificationSoundTrigger": "on_change"
    }
  ]
}
```

App `config` is **not** returned. It holds whatever the app's schema defines,
which for many apps includes API keys and OAuth tokens, and a device API key is
a lower bar than a logged-in session. Config can be written (see below) but
never read back.

### Get Installation

```
GET /v0/devices/{id}/installations/{iname}
```

Returns details for a specific app installation.

### Update Installation

```
PATCH /v0/devices/{id}/installations/{iname}
Content-Type: application/json
```

Update installation settings. All fields are optional; omitting one leaves it
alone.

**Request:**
```json
{
  "enabled": true,
  "pinned": false,
  "renderIntervalMin": 5,
  "displayTimeSec": 30,

  "startTime": "09:00",
  "endTime": "17:00",
  "days": ["monday", "wednesday", "friday"],

  "autoPin": false,
  "colorFilter": "dimmed",
  "showFullAnimation": "true",
  "notificationSound": "chime",
  "notificationSoundTrigger": "on_change",

  "config": { "timezone": "America/New_York" }
}
```

| Field | Notes |
|-------|-------|
| `startTime` / `endTime` | `"HH:MM"`. `""` clears. A start later than the end wraps overnight. |
| `days` | Lowercase day names. `[]` means every day. |
| `colorFilter` | One of the filters the app config page offers. `""` or `"inherit"` falls back to the device setting. |
| `showFullAnimation` | `"true"` / `"false"`, or `"auto"` to inherit. Lets an animation run past the app's display time. |
| `notificationSound` | Sound name (`"chime"`, `"ding"`, `"bell"`, `"pop"`, `"alert"`), custom uploaded sound filename, full URL (`"http(s)://..."`), piezo tone string, or `""` / `null` to disable. |
| `notificationSoundTrigger` | `"every_display"` (play every time app is shown in display rotation) or `"on_change"` (play only when rendered WebP image hash changes). Defaults to `"every_display"`. |
| `config` | Replaces the app's whole config map — there is no per-key merge, so send the full object. **Write-only:** it is never returned by GET or in this response. |

**Response:** Updated installation object, in the same shape `GET` returns.

### Delete Installation

```
DELETE /v0/devices/{id}/installations/{iname}
```

Removes an app installation and its associated WebP files.

**Response:** `200 OK` — `"App deleted."`

---

## Push (Render & Display)

### Push App

```
POST /v0/devices/{id}/push_app
Content-Type: application/json
```

Renders an app and pushes it to the device. If `background` is `false`, the device immediately interrupts its current display and shows the pushed image.

**Request:**
```json
{
  "app_id": "clock",
  "installationID": "my-clock",
  "config": {
    "timezone": "America/New_York"
  },
  "background": false
}
```

| Field | Required | Description |
|-------|----------|-------------|
| `app_id` | No* | The app identifier (e.g. `"clock"`, `"weather"`). Required only if `installationID` is not provided or references a non-existent installation. |
| `installationID` | No | Installation name. If provided and valid, the app path is inferred from the existing installation, and its saved config is used if `config` is omitted. |
| `config` | No | App configuration. If omitted and `installationID` is provided, uses saved config from that installation. |
| `background` | No | If `true`, saves the image without interrupting the device (default: `false`) |
| `sound` | No | Sound to trigger simultaneously with the push (e.g. `"touchdown.mp3"`, `"chime"`, or URL) |

**Response:** `200 OK` — `"App pushed."`

**Examples:**

Push with explicit app_id and sound (e.g. sports score alert):
```bash
curl -X POST \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{"app_id": "nfl_scores", "sound": "touchdown.mp3", "background": false}' \
  http://localhost:8000/v0/devices/gen1/push_app
```

Activate an existing installation (app_id inferred from installation):
```bash
curl -X POST \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{"installationID": "851", "background": false}' \
  http://localhost:8000/v0/devices/gen1/push_app
```

### Push Raw Image

```
POST /v0/devices/{id}/push
Content-Type: application/json
```

Pushes a base64-encoded WebP image directly to the device, optionally triggering a simultaneous sound alert.

**Request:**
```json
{
  "installationID": "my-image",
  "image": "<base64-encoded-webp>",
  "background": false,
  "sound": "chime"
}
```

| Field | Required | Description |
|-------|----------|-------------|
| `installationID` | No | Identifier for the pushed image |
| `image` | Yes | Base64-encoded WebP image bytes |
| `background` | No | If `true`, saves without interrupting (default: `false`) |
| `sound` | No | Optional sound identifier to play immediately with the image |

**Response:** `200 OK` — `"WebP received."`

**Example:**
```bash
curl -X POST \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{
    "installationID": "custom",
    "image": "'$(base64 -w0 image.webp)'",
    "background": false
  }' \
  http://localhost:8000/v0/devices/gen1/push
```

---

## Common Patterns

### Activate an existing app immediately

1. Push using the installationID — app path and config are inferred from the installation:
```bash
curl -X POST \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{"installationID": "851", "background": false}' \
  http://localhost:8000/v0/devices/gen1/push_app
```

### Enable/disable an app

```bash
curl -X PATCH \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{"enabled": false}' \
  http://localhost:8000/v0/devices/gen1/installations/851
```

### Pin an app (always show it)

```bash
curl -X PATCH \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{"pinned": true}' \
  http://localhost:8000/v0/devices/gen1/installations/851
```

### Set device brightness

```bash
curl -X PATCH \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{"brightness": 50}' \
  http://localhost:8000/v0/devices/gen1
```

### Trigger a notification sound programmatically

Via curl / Home Assistant / Webhook:
```bash
curl -X POST \
  -H "Authorization: Bearer <key>" \
  -H "Content-Type: application/json" \
  -d '{"sound": "alert"}' \
  http://localhost:8000/v0/devices/gen1/sound
```

Via Pixlet Starlark app:
```python
load("http.star", "http")

def main(config):
    server = config.get("tronbyt_url", "http://tronbyt.local:8000")
    device_id = config.get("device_id")
    api_key = config.get("api_key")
    http.post(
        "%s/v0/devices/%s/sound?key=%s" % (server, device_id, api_key),
        json_body = {"sound": "ding"},
    )
```

---

## Error Responses

| Status | Meaning |
|--------|---------|
| `400` | Invalid JSON, missing fields, or bad values |
| `401` | Missing or invalid API key |
| `404` | Device or installation not found |
| `500` | Internal server error |

Error responses are plain text with a brief message.
