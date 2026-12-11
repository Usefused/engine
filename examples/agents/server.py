"""Two local A2A fixtures for testing Fused's registry and directed access grants."""
import json
import uuid
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlsplit

AGENTS = {"support": "Answers support questions", "billing": "Explains invoice status"}
TASKS = {}


def card(name):
    """Describe a fixture with the finite protocol supported by the test branch."""
    return {
        "name": name.title() + " Agent", "description": AGENTS[name], "version": "1.0.0",
        "supportedInterfaces": [{"url": "http://127.0.0.1:8766/" + name,
                                 "protocolBinding": "HTTP+JSON", "protocolVersion": "1.0"}],
        "capabilities": {}, "defaultInputModes": ["text/plain"], "defaultOutputModes": ["text/plain"],
        "skills": [{"id": name, "name": name.title(), "description": AGENTS[name], "tags": [name]}],
    }


class AgentHandler(BaseHTTPRequestHandler):
    def reply(self, status, body):
        """Return one finite JSON response without cookies or external side effects."""
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/a2a+json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        """Serve publisher cards and task results for each independently named fixture."""
        parts = urlsplit(self.path).path.strip("/").split("/")
        # Unknown deployments cannot return a different agent's metadata.
        if not parts or parts[0] not in AGENTS:
            self.reply(404, {"error": "Unknown fixture"})
            return
        name = parts[0]
        # Cards are public publisher metadata; Fused still controls runtime discovery independently.
        if parts[1:] == [".well-known", "agent-card.json"]:
            self.reply(200, card(name))
            return
        # Task storage stays scoped to the fixture that originally accepted the message.
        if len(parts) == 3 and parts[1] == "tasks" and (name, parts[2]) in TASKS:
            self.reply(200, TASKS[(name, parts[2])])
            return
        self.reply(404, {"error": "Unknown task"})

    def do_POST(self):
        """Accept one message or cancellation; fixture output makes gateway handle translation visible."""
        parts = urlsplit(self.path).path.strip("/").split("/")
        # The demo runs only known agents and never proxies arbitrary URLs.
        if not parts or parts[0] not in AGENTS:
            self.reply(404, {"error": "Unknown fixture"})
            return
        name = parts[0]
        # Sending returns a task so follow-up ownership and revocation can be tested.
        if parts[1:] == ["message:send"]:
            size = int(self.headers.get("Content-Length", "0"))
            # Bound memory even when the demo is contacted directly instead of through Fused.
            if size < 1 or size > 1048576:
                self.reply(400, {"error": "Invalid message size"})
                return
            try:
                request = json.loads(self.rfile.read(size))
                context = request["message"].get("contextId") or str(uuid.uuid4())
            except (ValueError, KeyError, TypeError):
                self.reply(400, {"error": "Invalid message"})
                return
            task = {"id": str(uuid.uuid4()), "contextId": context, "status": {"state": "TASK_STATE_WORKING"}}
            TASKS[(name, task["id"])] = task
            self.reply(200, {"task": task})
            return
        # Cancellation is an explicit state transition on an existing task in this fixture.
        if len(parts) == 3 and parts[1] == "tasks" and parts[2].endswith(":cancel"):
            task = TASKS.get((name, parts[2][:-7]))
            # An unknown task must not manufacture a successful cancellation receipt.
            if task is not None:
                task["status"] = {"state": "TASK_STATE_CANCELED"}
                self.reply(200, task)
                return
        self.reply(404, {"error": "Unknown task"})


# Bind loopback only: this unauthenticated fixture is for local product testing.
if __name__ == "__main__":
    print("Agent fixtures: http://127.0.0.1:8766 (Ctrl-C to stop)", flush=True)
    HTTPServer(("127.0.0.1", 8766), AgentHandler).serve_forever()
