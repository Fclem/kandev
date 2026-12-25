#!/usr/bin/env python3
"""A stand-in for the Anthropic Messages API, for rehearsals without a login.

It obeys the prompts in cases.mjs literally: it makes the tool call a prompt
spells out, then replies with one line. OMP, Kandev and the jobs are real. The
model is not, so a rehearsal proves nothing about how a model behaves.

Usage: scripted-provider.py PORT REQUEST_LOG
"""
import json
import re
import sys
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CALL = re.compile(r"Call the (\w+) tool exactly once with exactly this JSON input: ")
LOG = open(sys.argv[2], "a", buffering=1)


def blocks(message):
    content = message["content"]
    return [{"type": "text", "text": content}] if isinstance(content, str) else content


def text_of(message):
    return "\n".join(b.get("text", "") for b in blocks(message) if b["type"] == "text")


def decide(body):
    """Returns (tool, input) or a reply for the messages since the last reply."""
    turn = []
    for message in reversed(body["messages"]):
        if message["role"] == "assistant":
            break
        turn.insert(0, message)
    results = [b for m in turn for b in blocks(m) if b["type"] == "tool_result"]
    text = "\n".join(text_of(m) for m in turn)
    call = CALL.search(text)
    # After a cancelled call, its result comes together with the next prompt.
    if results and (call or "Reply with exactly: " not in text):
        asked = [t for t in map(text_of, body["messages"]) if CALL.search(t)][-1]
        marker = re.search(r"KANDEV-OMP-[A-Z-]+", json.dumps(results))
        echo = CALL.search(asked).group(1) == "bash" and "Then reply with only its output." in asked
        return None, marker.group() if echo and marker else "The call returned."
    if call:
        value, _ = json.JSONDecoder().raw_decode(text[call.end():])
        return call.group(1), value
    asked = re.findall(r"Reply with exactly: (\S+)", text)
    return None, asked[-1] if asked else "The job result arrived."


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):
        pass

    def send_json(self, status, value):
        data = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        LOG.write(json.dumps({"at": time.time(), "get": self.path}) + "\n")
        self.send_json(200, {"data": [], "has_more": False})

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["content-length"])))
        # The kind of login only, never its value.
        login = "oauth" if self.headers.get("authorization", "").startswith("Bearer sk-ant-oat") else "other"
        LOG.write(json.dumps({"at": time.time(), "post": self.path, "login": login, "body": body}) + "\n")
        if not self.path.split("?")[0].endswith("/v1/messages"):
            return self.send_json(404, {"type": "error", "error": {"type": "not_found_error", "message": "not scripted"}})
        tool, value = decide(body)
        # With an OAuth token OMP sends its tool names with a prefix. Its helper
        # requests, for a label, have no tools and quote the prompt.
        tool_names = {t["name"].removeprefix("_"): t["name"] for t in body.get("tools") or []}
        if tool and not tool_names:
            tool, value = None, "Kandev test"
        if value == "KANDEV-OMP-INLINE-SLOW" and body["max_tokens"] > 1024:  # Not a request for a label.
            time.sleep(90)
        tokens = len(json.dumps(body)) // 4
        usage = {"input_tokens": tokens, "output_tokens": 1, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}
        if tool:
            start = {"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex[:24], "name": tool_names[tool], "input": {}}
            delta = {"type": "input_json_delta", "partial_json": json.dumps(value)}
        else:
            start = {"type": "text", "text": ""}
            delta = {"type": "text_delta", "text": value}
        events = [
            {"type": "message_start", "message": {
                "id": "msg_" + uuid.uuid4().hex[:24], "type": "message", "role": "assistant", "model": body["model"],
                "content": [], "stop_reason": None, "stop_sequence": None, "usage": usage}},
            {"type": "content_block_start", "index": 0, "content_block": start},
            {"type": "content_block_delta", "index": 0, "delta": delta},
            {"type": "content_block_stop", "index": 0},
            {"type": "message_delta", "delta": {"stop_reason": "tool_use" if tool else "end_turn", "stop_sequence": None},
             "usage": {"output_tokens": 40}},
            {"type": "message_stop"},
        ]
        data = "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events).encode()
        self.send_response(200)
        self.send_header("content-type", "text/event-stream")
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
