#!/usr/bin/env python3
"""Run one command on the Mist controller API of an edge container.

Mist authorizes each connection on its own, so the command carries its login.
The request reaches the edge's curl on stdin, which keeps the login out of
process arguments. Prints Mist's response. Exits 2 when Mist refuses the login
or there is none to use, and 1 on any other failure.
"""

import argparse
import hashlib
import json
import subprocess
import sys

MAX_SENDS = 3


class MistError(ValueError):
    pass


class LoginRefused(MistError):
    pass


def credentials(container):
    try:
        inspected = subprocess.run(["docker", "inspect", container], check=True, capture_output=True, text=True, timeout=10)
        values = json.loads(inspected.stdout)[0]["Config"]["Env"]
        environment = dict(value.split("=", 1) for value in values if "=" in value)
    except (OSError, subprocess.SubprocessError, ValueError, LookupError, TypeError):
        raise MistError("the edge container cannot be inspected") from None
    password = environment.get("MIST_API_PASSWORD")
    if not password:
        raise LoginRefused("the edge container has no MIST_API_PASSWORD")
    # MistController's own default name.
    return environment.get("MIST_API_USERNAME") or "frameworks", password


def send(container, body, timeout):
    """One request on its own connection: its response, login status and challenge."""
    arguments = ["docker", "exec", "-i", container, "curl", "-q", "-fsS", "-m", str(timeout), "--noproxy", "*",
                 "-H", "Content-Type: application/json", "--data-binary", "@-", "http://127.0.0.1:4242/api2"]
    try:
        result = subprocess.run(arguments, input=json.dumps(body), check=True, capture_output=True, text=True, timeout=timeout + 5)
        response = json.loads(result.stdout)
        login = response["authorize"]
        return response, login["status"], login.get("challenge")
    except (OSError, subprocess.SubprocessError, ValueError, LookupError, TypeError, AttributeError):
        # Mist may have run the command, so nothing sends it again.
        raise MistError("the Mist API request failed or its response is unclear") from None


def call(container, command, timeout=10):
    if not isinstance(command, dict) or not command or "authorize" in command:
        raise MistError("the Mist API command is not a JSON object of commands")
    username, password = credentials(container)
    digest = hashlib.md5(password.encode()).hexdigest()
    _, status, challenge = send(container, {"authorize": {"username": username, "password": ""}}, timeout)
    if status == "OK":  # Mist trusts this connection and gives no challenge.
        challenge = None
    for attempt in range(MAX_SENDS + 1):
        if status == "NOACC":
            raise LoginRefused("Mist has no API account")
        if status not in ("OK", "CHALL"):
            raise MistError("the Mist API response has an unknown login status")
        if status == "CHALL" and not (isinstance(challenge, str) and challenge):
            raise MistError("Mist asked for a login without a challenge")
        if attempt == MAX_SENDS:
            break
        body = dict(command)
        if challenge:
            body["authorize"] = {"username": username, "password": hashlib.md5((digest + challenge).encode()).hexdigest()}
        response, status, following = send(container, body, timeout)
        if status == "OK":
            return response
        # On CHALL, Mist did not run the command.
        if status == "CHALL" and following and following == challenge:
            raise LoginRefused("Mist refused the API login")
        challenge = following
    raise LoginRefused("Mist refused the API login: its challenge kept changing")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--timeout", type=int, default=10, help="seconds for each request")
    parser.add_argument("container")
    parser.add_argument("command", help="JSON object")
    args = parser.parse_args()
    try:
        print(json.dumps(call(args.container, json.loads(args.command), args.timeout)))
    except LoginRefused as error:
        print(f"Mist API: {error}", file=sys.stderr)
        return 2
    except ValueError as error:
        print(f"Mist API: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
