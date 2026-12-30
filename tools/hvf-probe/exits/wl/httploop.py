import http.client, http.server, sys, threading

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def do_GET(self):
        body = b"x" * 1024
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *a):
        pass

s = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
threading.Thread(target=s.serve_forever, daemon=True).start()
n = int(sys.argv[1])
for i in range(n):
    # A new connection for each request.
    c = http.client.HTTPConnection("127.0.0.1", s.server_address[1])
    c.request("GET", "/")
    assert len(c.getresponse().read()) == 1024
    c.close()
print("requests", n)
