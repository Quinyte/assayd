"""An agent that knows about orders. Another agent, helpdesk, asks it."""
import json
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

NAME = "orders"  # the same name as in agent.yaml
ORDERS = {"1042": "ships on Friday", "1043": "was delivered on Monday"}


def answer(question):
    """Your agent goes here: call a model, look something up, anything."""
    for number, state in ORDERS.items():
        if number in question:
            return f"Order {number} {state}."
    return "I do not know that order."


# The rest is A2A 1.0, the protocol assayd and your callers speak. Leave it as it is.
CARD = {
    "name": NAME, "description": "Knows about orders", "version": "1.0.0",
    "supportedInterfaces": [
        {"url": "http://localhost:8080", "protocolBinding": "HTTP+JSON", "protocolVersion": "1.0"}],
    "capabilities": {}, "defaultInputModes": ["text/plain"], "defaultOutputModes": ["text/plain"],
    "skills": [{"id": "answer", "name": "Answer", "description": "Answers a question", "tags": ["example"]}],
}


class A2A(BaseHTTPRequestHandler):
    def do_GET(self):  # who are you?
        self.reply(200, CARD) if self.path == "/.well-known/agent-card.json" else self.reply(404, {})

    def do_POST(self):  # here is a question
        if self.path != "/message:send":
            return self.reply(404, {})
        message = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["message"]
        question = "".join(part.get("text", "") for part in message["parts"])
        text = answer(question)
        print(f"asked {question!r}, answered {text!r}", flush=True)
        self.reply(200, {"task": {
            "id": str(uuid.uuid4()), "contextId": str(uuid.uuid4()),
            "status": {"state": "TASK_STATE_COMPLETED"},
            "artifacts": [{"artifactId": "answer", "parts": [{"text": text}]}]}})

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/a2a+json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):  # print the questions, not every request
        pass


if __name__ == "__main__":
    ThreadingHTTPServer(("", 8080), A2A).serve_forever()
