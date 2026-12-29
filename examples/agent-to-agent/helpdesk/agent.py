"""An agent that asks another agent. ask() is the part to copy into yours."""
import http.client
import json
import os
import urllib.parse
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

NAME = "helpdesk"  # the same name as in agent.yaml


def answer(question):
    """Your agent goes here. This one leaves questions about orders to the orders agent."""
    if "order" in question.lower():
        return "I asked orders: " + ask("orders", question)
    return "Ask me about an order."


def ask(agent, question):
    """Asks an agent that agent.yaml names in spec.agents, and returns its answer."""
    # assayd puts a token here for each of those agents. The file's name is the address to ask for.
    tokens = os.environ.get("ASSAYD_AGENT_TOKEN_DIR")
    names = os.listdir(tokens) if tokens else []
    address = next((name for name in names if name.startswith(agent + ".")), None)
    if address is None:
        return f"no token for {agent}. Name it under agents in agent.yaml"
    with open(os.path.join(tokens, address)) as file:
        token = file.read()  # for every question: a token lasts an hour, and Kubernetes puts a new one here

    gateway = urllib.parse.urlsplit(os.environ["ASSAYD_AGENT_GATEWAY_URL"])
    connect = http.client.HTTPSConnection if gateway.scheme == "https" else http.client.HTTPConnection
    try:
        connection = connect(gateway.netloc, timeout=30)
        connection.request("POST", "/message:send", headers={
            "Host": address, "Authorization": f"Bearer {token}",
            "A2A-Version": "1.0", "Content-Type": "application/json",
        }, body=json.dumps({"message": {
            "messageId": str(uuid.uuid4()), "role": "ROLE_USER", "parts": [{"text": question}]}}))
        response = connection.getresponse()
        body = response.read()
    except (OSError, http.client.HTTPException) as error:
        return f"no answer ({error})"
    if response.status == 403:
        return f"refused, this agent is not on the list of {agent} (HTTP 403)"
    if response.status != 200:
        return f"no answer (HTTP {response.status})"

    # An agent answers with a message, or with a task that it has finished.
    reply = json.loads(body)
    if "message" in reply:
        parts = reply["message"]["parts"]
    elif reply["task"]["status"]["state"] == "TASK_STATE_COMPLETED":
        parts = [part for artifact in reply["task"].get("artifacts", []) for part in artifact["parts"]]
    else:
        return f"no answer ({reply['task']['status']['state']})"
    return " ".join(part["text"] for part in parts if "text" in part)


# The rest is A2A 1.0, the protocol assayd and your callers speak. Leave it as it is.
CARD = {
    "name": NAME, "description": "Answers customers", "version": "1.0.0",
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
