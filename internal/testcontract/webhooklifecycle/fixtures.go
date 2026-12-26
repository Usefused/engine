package webhooklifecyclefixtures

import "fmt"

// JSON returns an Engine-owned copy of a frozen webhook lifecycle contract JSON
// fixture so standalone Engine CI never depends on an external monorepo
// contract-fixtures checkout.
func JSON(name string) []byte {
	switch name {
	case "v1_googledrive.json":
		return []byte(webhookLifecycleGoogleDriveV1)
	case "v1_stripe.json":
		return []byte(webhookLifecycleStripeV1)
	case "v1_msgraph.json":
		return []byte(webhookLifecycleMSGraphV1)
	default:
		panic(fmt.Sprintf("unknown Engine webhook lifecycle contract fixture %q", name))
	}
}

const webhookLifecycleGoogleDriveV1 = `{
  "version": 1,
  "scope": "connection",
  "inputs": [
    {
      "name": "includeItemsFromAllDrives",
      "type": "boolean",
      "default": true
    },
    {
      "name": "supportsAllDrives",
      "type": "boolean",
      "default": true
    }
  ],
  "verify": {
    "mode": "channel_token",
    "channel_id": {
      "location": "header",
      "name": "X-Goog-Channel-ID"
    },
    "channel_token": {
      "location": "header",
      "name": "X-Goog-Channel-Token"
    },
    "resource_id": {
      "location": "header",
      "name": "X-Goog-Resource-ID"
    },
    "ignore_events": [
      "sync"
    ]
  },
  "prepare": [
    {
      "operation_id": "drive.changes.getStartPageToken",
      "bindings": [
        {
          "location": "query",
          "name": "supportsAllDrives",
          "value": "${webhook.params.supportsAllDrives}"
        }
      ],
      "extract": {
        "state_paths": {
          "page_token": "startPageToken"
        }
      }
    }
  ],
  "register": {
    "operation_id": "drive.changes.watch",
    "bindings": [
      {
        "location": "query",
        "name": "pageToken",
        "value": "${webhook.state.page_token}"
      },
      {
        "location": "query",
        "name": "includeItemsFromAllDrives",
        "value": "${webhook.params.includeItemsFromAllDrives}"
      },
      {
        "location": "query",
        "name": "supportsAllDrives",
        "value": "${webhook.params.supportsAllDrives}"
      },
      {
        "location": "body",
        "name": "id",
        "value": "${webhook.channel_id}"
      },
      {
        "location": "body",
        "name": "type",
        "value": "web_hook"
      },
      {
        "location": "body",
        "name": "address",
        "value": "${webhook.callback_url}"
      },
      {
        "location": "body",
        "name": "token",
        "value": "${webhook.channel_token}"
      },
      {
        "location": "body",
        "name": "expiration",
        "value": "${webhook.expires_at_ms}"
      }
    ],
    "extract": {
      "remote_id_path": "id",
      "resource_id_path": "resourceId",
      "expires_at_path": "expiration",
      "expires_at_format": "unix_millis"
    }
  },
  "renewal": {
    "strategy": "recreate",
    "requested_ttl_seconds": 86400,
    "default_ttl_seconds": 86400,
    "renew_before_seconds": 14400,
    "grace_window_seconds": 300
  },
  "unregister": {
    "operation_id": "drive.channels.stop",
    "bindings": [
      {
        "location": "body",
        "name": "id",
        "value": "${webhook.channel_id}"
      },
      {
        "location": "body",
        "name": "resourceId",
        "value": "${webhook.resource_id}"
      }
    ]
  },
  "hydrate": {
    "step": {
      "operation_id": "drive.changes.list",
      "bindings": [
        {
          "location": "query",
          "name": "pageToken",
          "value": "${webhook.state.page_token}"
        },
        {
          "location": "query",
          "name": "includeItemsFromAllDrives",
          "value": "${webhook.params.includeItemsFromAllDrives}"
        },
        {
          "location": "query",
          "name": "supportsAllDrives",
          "value": "${webhook.params.supportsAllDrives}"
        },
        {
          "location": "query",
          "name": "fields",
          "value": "nextPageToken,newStartPageToken,changes(changeType,time,removed,fileId,driveId,file(id,name,mimeType,modifiedTime,trashed,parents,webViewLink))"
        }
      ]
    },
    "items_path": "changes",
    "next_page_token_path": "nextPageToken",
    "page_token_binding": "pageToken",
    "new_cursor_path": "newStartPageToken",
    "cursor_state_key": "page_token",
    "max_pages_per_ping": 5,
    "delivery_mode": "fan_out",
    "fallback_event_name": "change"
  }
}`

const webhookLifecycleStripeV1 = `{
  "version": 1,
  "scope": "workspace",
  "verify": {
    "mode": "inherited"
  },
  "register": {
    "operation_id": "PostWebhookEndpoints",
    "bindings": [
      {
        "location": "body",
        "name": "url",
        "value": "${webhook.callback_url}"
      },
      {
        "location": "body",
        "name": "enabled_events",
        "value": "${webhook.events}"
      }
    ],
    "extract": {
      "remote_id_path": "id",
      "signing_secret_path": "secret"
    }
  },
  "unregister": {
    "operation_id": "DeleteWebhookEndpointsWebhookEndpoint",
    "bindings": [
      {
        "location": "path",
        "name": "webhook_endpoint",
        "value": "${webhook.remote_id}"
      }
    ]
  }
}`

const webhookLifecycleMSGraphV1 = `{
  "version": 1,
  "scope": "connection",
  "inputs": [
    {
      "name": "resource",
      "type": "string",
      "required": true,
      "description": "Graph resource path to watch for change notifications"
    },
    {
      "name": "changeType",
      "type": "string",
      "default": "created,updated"
    }
  ],
  "verify": {
    "mode": "channel_token",
    "channel_id": {
      "location": "body",
      "path": "$.value.0.subscriptionId"
    },
    "channel_token": {
      "location": "body",
      "path": "$.value.0.clientState"
    }
  },
  "register": {
    "operation_id": "subscriptions.create",
    "bindings": [
      {
        "location": "body",
        "name": "id",
        "value": "${webhook.channel_id}"
      },
      {
        "location": "body",
        "name": "changeType",
        "value": "${webhook.params.changeType}"
      },
      {
        "location": "body",
        "name": "notificationUrl",
        "value": "${webhook.callback_url}"
      },
      {
        "location": "body",
        "name": "resource",
        "value": "${webhook.params.resource}"
      },
      {
        "location": "body",
        "name": "expirationDateTime",
        "value": "${webhook.expires_at_rfc3339}"
      },
      {
        "location": "body",
        "name": "clientState",
        "value": "${webhook.channel_token}"
      }
    ],
    "extract": {
      "remote_id_path": "id",
      "expires_at_path": "expirationDateTime",
      "expires_at_format": "rfc3339"
    }
  },
  "renewal": {
    "strategy": "patch",
    "requested_ttl_seconds": 252000,
    "default_ttl_seconds": 252000,
    "renew_before_seconds": 21600,
    "renew_step": {
      "operation_id": "subscriptions.update",
      "bindings": [
        {
          "location": "path",
          "name": "subscription-id",
          "value": "${webhook.remote_id}"
        },
        {
          "location": "body",
          "name": "expirationDateTime",
          "value": "${webhook.expires_at_rfc3339}"
        }
      ],
      "extract": {
        "expires_at_path": "expirationDateTime",
        "expires_at_format": "rfc3339"
      }
    }
  },
  "unregister": {
    "operation_id": "subscriptions.delete",
    "bindings": [
      {
        "location": "path",
        "name": "subscription-id",
        "value": "${webhook.remote_id}"
      }
    ]
  }
}`
