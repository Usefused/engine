# Unified App execution on Windows

Unified Apps execute inside Fused Engine's embedded **QuickJS WebAssembly (`wazero` + `quickjs-ng`)** sandbox. Because isolation is enforced by WebAssembly linear memory with zero WASI filesystem, network, or environment imports, **no OS-specific sandbox, AppContainer, seccomp profile, AppArmor profile, or separate worker binary** is required.

## Native Windows and Docker Desktop

- **Native Windows (`fused-engine.exe`)**: Cross-compiles cleanly with `CGO_ENABLED=0` and runs Unified Apps directly using the same embedded QuickJS WebAssembly sandbox as Linux and macOS (Note: native Windows runtime CI verification on a Windows host is still recommended before treating native `.exe` as a primary production target; TypeScript source compilation still requires Node on `PATH`).
- **Linux container on Docker Desktop (WSL2)**: Uses standard `RuntimeDefault` seccomp with no custom `seccomp.json` or AppArmor setup. See [`deploy/unified-app-workers/README.md`](../deploy/unified-app-workers/README.md) for the hardened Compose configuration.

Set `FUSED_UNIFIED_APP_WORKER_REQUIRED=true` and verify `/health` reports `unified_app_worker_ready: true`.
