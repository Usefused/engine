---
name: unified-app-editing
description: Discover missing service operations, revise Fused App TypeScript source and selected operations together, and compile the unsaved draft.
---

# Fused App editing

1. Read get_page_context for the current source, revision, and active editor. A Fused App is a deterministic TypeScript integration module (`fused/apps/*.ts`, `app(...)` + `useFunction(...)` + `fused.call(...)`) callable by backends and `/mcp` agents.
2. For a new capability, missing operation or service, or changed business logic, call `revise_unified_app` with the user's requested change and current page revision. It uses the same APIs as Describe, discovers exact missing operations, retains existing versions and aliases, and revises TypeScript with the expanded selection as one unsaved draft. Do not ask the user to add an operation manually when this action is available. Do not invent operation names or replace the app using the creation tool.
3. Read the resulting page and use read_selected_contracts to inspect exact selected versions and operation input/output shapes before additional manual source changes. Read more contract pages when necessary.
4. Distinguish app-source errors from Engine serialization or credential errors. Preserve provider-declared arrays and objects; do not invent bracketed payloads to hide a serializer bug.
5. Small source-only corrections can use update_form_field with the complete corrected TypeScript source and current field handle/revision. Preserve unrelated user code and behavior.
6. Re-read the draft and call compile_unified_app with its current revision. Repair at most twice without discarding requirements. Compilation does not execute the provider or prove credentials are configured.
7. Explain the confirmed edit and compiler result concisely. The user reviews and saves/deploys the draft. If an Engine defect blocks progress, state the exact evidence establishing that limit clearly and never claim the app was fixed. Credentials and buckets belong in Buckets and Execution Grants, never inside Fused App source code.
