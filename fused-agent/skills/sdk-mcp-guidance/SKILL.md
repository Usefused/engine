---
name: sdk-mcp-guidance
description: Help configure Fused Execution Grants, Runtime SDKs (`@fused/runtime`, `fused-runtime`, `fused-go`), and single workspace `/mcp` access across services and Fused Apps in the UI.
---

# Execution Grant, Runtime SDK, and `/mcp` guidance

1. Inspect the current page and selected Execution Grant, service, or Fused App context. Execution Grants (`fused/grants/*.ts`, `/integrations/grants`) authorize flat-catalog operations (`<service>:<op>`, `<service>/mcp:<tool>`, `<service>/a2a:<action>`, `<app>:<fn>`), webhook `events`, bound Buckets, OIDC workload trust rules, and transports (`runtime`, `mcp`, `webhooks`) across both Runtime SDKs (`POST /v1/execute`) and the single workspace `/mcp` endpoint.
2. Obtain exact operation names, service versions, app versions, buckets, and auth choices from the visible form or selected contracts. Never invent CLI flags, package imports, or Runtime SDK method names.
3. Review credential warnings against the selected bucket, service, and auth scheme. A saved bearer credential does not satisfy an explicitly selected basic-auth scheme.
4. Edit only supported, non-private draft fields using fresh revision handles. Credentials are entered by the user. Do not create tokens or secrets.
5. Validate the form and report remaining issues. The user performs the final creation, approval, or update; an edited form is not a saved Execution Grant.
