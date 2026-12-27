#!/usr/bin/env python3
"""Exit 0 only when a stack S3 bucket has no object under the given prefix."""

import datetime
import hashlib
import hmac
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET


def sign(key, message):
    return hmac.new(key, message.encode(), hashlib.sha256).digest()


def signed_get(bucket, key="", query=""):
    """The body of a SigV4-signed GET of a bucket listing or one object."""
    return signed_request("GET", bucket, key, query)


def signed_request(method, bucket, key="", query="", body=b""):
    """The response body of a SigV4-signed request to the stack S3 store."""
    endpoint = os.environ.get("STACK_S3_ENDPOINT", "http://s3:8080")
    host = urllib.parse.urlsplit(endpoint).netloc
    path = "/" + urllib.parse.quote(bucket, safe="")
    if key:
        path += "/" + urllib.parse.quote(key, safe="/")
    now = datetime.datetime.now(datetime.timezone.utc)
    date = now.strftime("%Y%m%d")
    stamp = now.strftime("%Y%m%dT%H%M%SZ")
    payload_hash = hashlib.sha256(body).hexdigest()
    headers = {"host": host, "x-amz-content-sha256": payload_hash, "x-amz-date": stamp}
    signed_headers = ";".join(sorted(headers))
    canonical = "\n".join(
        [method, path, query, "".join(f"{k}:{headers[k]}\n" for k in sorted(headers)), signed_headers, payload_hash]
    )
    region = os.environ.get("STACK_S3_REGION", "us-east-1")
    scope = f"{date}/{region}/s3/aws4_request"
    to_sign = "\n".join(["AWS4-HMAC-SHA256", stamp, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    secret = os.environ.get("STACK_S3_SECRET_KEY", "frameworks-secret")
    access = os.environ.get("STACK_S3_ACCESS_KEY", "frameworks")
    signing_key = sign(sign(sign(sign(("AWS4" + secret).encode(), date), region), "s3"), "aws4_request")
    signature = hmac.new(signing_key, to_sign.encode(), hashlib.sha256).hexdigest()
    request = urllib.request.Request(
        endpoint + path + ("?" + query if query else ""), data=body if method != "GET" else None, method=method
    )
    request.add_header("x-amz-content-sha256", payload_hash)
    request.add_header("x-amz-date", stamp)
    request.add_header(
        "Authorization",
        f"AWS4-HMAC-SHA256 Credential={access}/{scope}, SignedHeaders={signed_headers}, Signature={signature}",
    )
    with urllib.request.urlopen(request, timeout=30) as response:
        return response.read()


def list_prefix(bucket, prefix):
    root = ET.fromstring(signed_get(bucket, query="list-type=2&prefix=" + urllib.parse.quote(prefix, safe="")))
    keys = [node.text for node in root.findall(".//{*}Contents/{*}Key") if node.text]
    truncated = root.findtext(".//{*}IsTruncated")
    return keys, truncated == "true"


def main():
    if len(sys.argv) != 3:
        sys.exit("usage: s3-prefix-empty.py <bucket> <prefix>")
    # Exit 2 stops the caller's wait as a refusal, so it is reserved for a
    # listing the store rejected (endpoint, bucket or keys are wrong). A read
    # that timed out, a dropped connection or a 5xx is retried like a prefix
    # that still has objects.
    try:
        keys, truncated = list_prefix(sys.argv[1], sys.argv[2])
    except urllib.error.HTTPError as error:
        print(f"S3 prefix check failed: {error}", file=sys.stderr)
        return 1 if error.code >= 500 else 2
    except (OSError, ET.ParseError) as error:
        print(f"S3 prefix check failed: {error}", file=sys.stderr)
        return 1
    if keys or truncated:
        print(f"S3 prefix still has {len(keys)} object(s): {keys[:3]}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
