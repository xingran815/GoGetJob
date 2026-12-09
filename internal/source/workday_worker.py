"""Send one HTTP request with curl_cffi for the Workday client (issue #35).

Go (pythonTransport) starts this script once per request:

    stdin   {"method": "POST", "url": "https://...",
             "headers": [["Accept", "application/json"], ...],
             "body": "<base64>" or null,
             "timeout": 9.5,             # seconds left for this request
             "max_body_bytes": 20971520} # read at most this + 1 bytes
    stdout  {"status": 200, "headers": [["Content-Type", "..."], ...],
             "body": "<base64>"}         # decoded: no gzip any more
    exit 0  the answer is on stdout, whatever its status (404, 429, 3xx)
    exit 1  no answer (network error, timeout, bad input): reason on stderr

Rules: impersonate Chrome (TLS fingerprint, User-Agent, Accept-Encoding
and Chrome's other default headers); Go's User-Agent is dropped. No
retry, no redirect following: Go's http.Client follows redirects and
decides what a status means; Go also does all pausing between requests.
"""

import base64
import json
import sys


def main():
    from curl_cffi import requests  # inside main: a missing curl_cffi is one line on stderr

    request = json.load(sys.stdin)

    headers = []
    accept_encoding = None
    for name, value in request["headers"]:
        lname = name.lower()
        if lname == "accept-encoding":
            # Never sent as a plain header: curl would leave the body
            # compressed. Passed as accept_encoding, but impersonate
            # replaces it with Chrome's list; curl decodes all of them.
            accept_encoding = value
            continue
        if lname == "user-agent":
            # Chrome's User-Agent from impersonate, not Go's gogetjob/1.0:
            # a non-browser User-Agent with a browser TLS fingerprint
            # looks more like a bot than either alone.
            continue
        headers.append((name, value))

    body = request.get("body")
    data = base64.b64decode(body) if body is not None else None
    max_body_bytes = request["max_body_bytes"]

    response = requests.request(
        request["method"],
        request["url"],
        headers=headers,
        data=data,
        timeout=request["timeout"],
        allow_redirects=False,
        accept_encoding=accept_encoding,
        stream=True,
        impersonate="chrome",
    )
    try:
        # Read one byte over the limit at most: Go then sees "too big",
        # and a huge answer never fills the memory.
        chunks = []
        size = 0
        for chunk in response.iter_content():
            chunks.append(chunk)
            size += len(chunk)
            if size > max_body_bytes:
                break
        content = b"".join(chunks)[: max_body_bytes + 1]
    finally:
        response.close()

    answer_headers = [
        [name, value]
        for name, value in response.headers.multi_items()
        # The body is decoded already: its old encoding and length are wrong.
        if name.lower() not in ("content-encoding", "content-length")
    ]
    json.dump(
        {
            "status": response.status_code,
            "headers": answer_headers,
            "body": base64.b64encode(content).decode("ascii"),
        },
        sys.stdout,
    )


if __name__ == "__main__":
    try:
        main()
    except Exception as error:  # one line for Go's error text, no traceback
        print(f"{type(error).__name__}: {error}", file=sys.stderr)
        sys.exit(1)
