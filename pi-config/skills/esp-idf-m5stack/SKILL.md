---
name: esp-idf-m5stack
description: Build, emulate (esp-emu / QEMU), and verify ESP32 / ESP32-S3 / M5Stack firmware using idf.py, esp-emu, and the host device-broker MCP for USB hardware.
---

# ESP32 / ESP-IDF Autonomous Development Workflow

You have three layers available for ESP32 firmware development:

1. **Build (`idf.py`)** — container shim forwarding safe build commands to the host Windows ESP-IDF installation.
2. **Emulation (`esp-emu` & `idf.py qemu`)** — `esp-emu` (Espressif `esp-emulator`) is installed directly inside this container at `/usr/local/bin/esp-emu` for fast, deterministic firmware execution without hardware.
3. **Physical USB Hardware (`device-broker` MCP)** — host-side `esp-device-broker-mcp` accessed via `mcp_list_servers`, `mcp_list_tools`, and `mcp_call` (no raw USB access inside the container).

---

## 1. Build with `idf.py`

Set the target chip before building if `sdkconfig` is not yet configured:
- **ESP32 (e.g., M5Stack Atom Lite / Matrix / Echo)**: `idf.py set-target esp32`
- **ESP32-S3 (e.g., M5Stack Cardputer / AtomS3 / CoreS3)**: `idf.py set-target esp32s3`
- **RISC-V targets**: `idf.py set-target esp32c3` / `esp32c6` / `esp32p4`

Supported `idf.py` commands:
- `idf.py build` — builds firmware into `/workspace/build/`
- `idf.py merge-bin` — merges bootloader, partition table, and app into a single flash image
- `idf.py size` — prints RAM/Flash usage summary
- `idf.py qemu` — runs host QEMU (bounded to 15s)
- `idf.py fullclean` — cleans build artifacts

---

## 2. Emulate Locally with `esp-emu` (Preferred Before Real Hardware)

`esp-emu` runs directly inside this container and boots the chip's real ROM, bootloader, and application firmware.

1. Check available options and supported chips:
   `esp-emu --help`
2. Run a built project or merged flash image with deterministic bounds (always pass a timeout or exit pattern in automated loops so commands never hang):
   - Use `--timeout` / `--exit-on` (check exact flags via `esp-emu --help`) to verify boot banner, `app_main`, self-tests, and absence of `Guru Meditation Error` / `abort()` / `assert failed`.
3. Add an `esp-emu` check to `.pi/verifier.json` when doing autonomous iteration so `verify_metrics` validates both compilation and runtime behavior automatically.

---

## 3. Physical USB Device via `device-broker` MCP

Never attempt raw serial/USB access from inside the container. Instead, use the host `device-broker` MCP tools:

1. Discover available MCP servers and tool schemas:
   - `mcp_list_servers`
   - `mcp_list_tools` with `server: "device-broker"`
2. Start with read-only status checks:
   - `mcp_call(server="device-broker", tool="status", arguments={"request": {"view": "identity"}})`
   - `mcp_call(server="device-broker", tool="status", arguments={"request": {"view": "device"}})`
   - `mcp_call(server="device-broker", tool="status", arguments={"request": {"view": "targets"}})`
3. For device operations (`observe`, `observe_firmware`, `restart`, `hello`, `capture`, `backup`, `flash`, `restore`):
   - Open a logical work session: `session(action="open")` → request the lease: `session(action="request")`
   - Prepare an immutable plan: `submit(kind=..., job_id=..., session=...)`
   - Execute the returned `plan_hash` using the `execute_tool` specified by `submit` (`execute` for non-destructive ops, `flash` for `flash`/`restore`)
   - Poll completion with `status(view="job", job_id=...)` and read logs with `status(view="logs", stream="device", ...)` or screenshots with `status(view="capture", job_id=...)`
   - Always release and close when done: `session(action="release")` and `session(action="close")`

Note: `device-broker` only operates on pre-registered devices and build profiles. Always validate in `esp-emu` first before touching physical hardware.
