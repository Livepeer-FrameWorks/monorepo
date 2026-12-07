"""Replaces the stack's Listmonk API user and prints its new token.

Listmonk returns an API user's token only in the response that creates the
user, so a slot that comes up again cannot read the old one back: it signs in
as the Super Admin, deletes any API user of the same name and creates it anew.

    LISTMONK_ADMIN_USER / LISTMONK_ADMIN_PASSWORD / LISTMONK_API_USERNAME (env)
    python3 listmonk-api-user.py http://listmonk:9000
"""

import http.cookiejar
import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request


def main() -> int:
    base = sys.argv[1].rstrip("/")
    admin = os.environ["LISTMONK_ADMIN_USER"]
    password = os.environ["LISTMONK_ADMIN_PASSWORD"]
    api_user = os.environ["LISTMONK_API_USERNAME"]
    opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))

    def call(method: str, path: str, body=None):
        data = None if body is None else json.dumps(body).encode()
        req = urllib.request.Request(base + path, data=data, method=method)
        if data is not None:
            req.add_header("Content-Type", "application/json")
        with opener.open(req, timeout=10) as resp:
            return json.load(resp)

    # /api/health needs a session too; the login page answers once the app is up.
    deadline = time.time() + 180
    while True:
        try:
            opener.open(base + "/admin/login", timeout=10).read()
            break
        except (urllib.error.URLError, OSError, ValueError) as err:
            if time.time() > deadline:
                print(f"listmonk did not become healthy: {err}", file=sys.stderr)
                return 1
            time.sleep(2)

    form = urllib.parse.urlencode({"username": admin, "password": password, "next": "/admin"}).encode()
    opener.open(urllib.request.Request(base + "/admin/login", data=form, method="POST"), timeout=10).read()
    try:
        users = call("GET", "/api/users")["data"]
    except urllib.error.HTTPError as err:
        print(f"listmonk admin sign-in failed: HTTP {err.code}", file=sys.stderr)
        return 1

    for user in users:
        if user.get("username") == api_user:
            call("DELETE", f"/api/users/{user['id']}")
    created = call(
        "POST",
        "/api/users",
        {"username": api_user, "name": api_user, "type": "api", "status": "enabled", "user_role_id": 1},
    )["data"]
    token = created.get("password") or ""
    if len(token) < 16:
        print("listmonk created the API user without returning its token", file=sys.stderr)
        return 1
    print(token)
    return 0


if __name__ == "__main__":
    sys.exit(main())
