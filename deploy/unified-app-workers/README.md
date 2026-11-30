# Run Unified Apps in a Linux Engine container

Use this Compose bundle on a Linux Docker host, macOS Docker Desktop, or Windows Docker Desktop. Unified Apps run inside Fused Engine's embedded **QuickJS WebAssembly (`wazero` + `quickjs-ng`)** sandbox, so **no custom `seccomp.json` profile, no AppArmor profile, no user namespaces, and no separate worker binary** are required. Standard Docker `RuntimeDefault` seccomp works out of the box.

## Obtain the deployment files

Full and headless images include this directory at `/app/deploy/unified-app-workers`. Extract it from an image if you want the reference Compose file:

```sh
export FUSED_ENGINE_IMAGE='your-pinned-fused-linux-image'
docker pull "$FUSED_ENGINE_IMAGE"
FUSED_PROFILE_CONTAINER=$(docker create "$FUSED_ENGINE_IMAGE")
mkdir -p fused-worker
docker cp "$FUSED_PROFILE_CONTAINER:/app/deploy/unified-app-workers/." ./fused-worker/
docker rm "$FUSED_PROFILE_CONTAINER"
cd fused-worker
```

## Start with Compose

```sh
export FUSED_ENGINE_IMAGE='your-pinned-fused-linux-image'
export FUSED_ENGINE_CONFIG='/absolute/path/to/your/engine.yaml'
# Optional capacity overrides: FUSED_ENGINE_CPUS, FUSED_ENGINE_MEMORY, FUSED_ENGINE_PIDS.
docker compose config --quiet
docker compose up -d
docker compose ps
curl --fail http://localhost:8081/health
```

The health response reports `unified_app_worker_ready: true`. With `FUSED_UNIFIED_APP_WORKER_REQUIRED=true`, `/health` returns HTTP 503 if the embedded sandbox probe fails.

The container runs as the unprivileged `fused` user with a read-only root filesystem, a writable runtime-data volume, bounded temporary storage, all Linux capabilities dropped, `no-new-privileges`, and standard `RuntimeDefault` seccomp. No Docker socket, privileged mode, or custom host security profiles are required.

## Isolation model

Each Unified App invocation runs in a fresh QuickJS realm inside WebAssembly linear memory with:

- Zero WASI filesystem, network, or environment access (only Fused's three bounded JSON host bridges: `fetch`, `dbGet`, `dbSet`).
- Hard per-runtime memory caps (`64 MiB` JS heap limit + `96 MiB` WASM linear-memory ceiling) and call-stack limit (`384 KiB`).
- Context-driven execution deadlines (`30s`) that terminate runaway loops cleanly.
- Deterministic `Date` and SplitMix64 `Math.random` controls for replay.
