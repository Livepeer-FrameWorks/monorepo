#!/usr/bin/env python3
"""Copy one object between the stack S3 store and a local file.

  s3-object.py get s3://bucket/key <file>
  s3-object.py put <file> s3://bucket/key

Standard library only, signed like s3-prefix-empty.py."""

import datetime
import hashlib
import hmac
import os
import sys
import urllib.parse
import urllib.request


def sign(key, message):
    return hmac.new(key, message.encode(), hashlib.sha256).digest()


def signed_request(method, bucket, key, body=b""):
    endpoint = os.environ.get("STACK_S3_ENDPOINT", "http://s3:8080")
    host = urllib.parse.urlsplit(endpoint).netloc
    path = "/" + urllib.parse.quote(bucket, safe="") + "/" + urllib.parse.quote(key, safe="/")
    now = datetime.datetime.now(datetime.timezone.utc)
    date, stamp = now.strftime("%Y%m%d"), now.strftime("%Y%m%dT%H%M%SZ")
    body_hash = hashlib.sha256(body).hexdigest()
    headers = {"host": host, "x-amz-content-sha256": body_hash, "x-amz-date": stamp}
    signed_headers = ";".join(sorted(headers))
    canonical = "\n".join(
        [method, path, "", "".join(f"{k}:{headers[k]}\n" for k in sorted(headers)), signed_headers, body_hash]
    )
    region = os.environ.get("STACK_S3_REGION", "us-east-1")
    scope = f"{date}/{region}/s3/aws4_request"
    to_sign = "\n".join(["AWS4-HMAC-SHA256", stamp, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    secret = os.environ.get("STACK_S3_SECRET_KEY", "frameworks-secret")
    access = os.environ.get("STACK_S3_ACCESS_KEY", "frameworks")
    signing_key = sign(sign(sign(sign(("AWS4" + secret).encode(), date), region), "s3"), "aws4_request")
    signature = hmac.new(signing_key, to_sign.encode(), hashlib.sha256).hexdigest()
    request = urllib.request.Request(endpoint + path, data=body if method == "PUT" else None, method=method)
    request.add_header("x-amz-content-sha256", body_hash)
    request.add_header("x-amz-date", stamp)
    request.add_header(
        "Authorization",
        f"AWS4-HMAC-SHA256 Credential={access}/{scope}, SignedHeaders={signed_headers}, Signature={signature}",
    )
    with urllib.request.urlopen(request, timeout=30) as response:
        return response.read()


def split_url(url):
    if not url.startswith("s3://"):
        sys.exit(f"not an s3://bucket/key URL: {url}")
    bucket, _, key = url[len("s3://") :].partition("/")
    if not bucket or not key:
        sys.exit(f"not an s3://bucket/key URL: {url}")
    return bucket, key


def main():
    if len(sys.argv) == 4 and sys.argv[1] == "get":
        bucket, key = split_url(sys.argv[2])
        with open(sys.argv[3], "wb") as f:
            f.write(signed_request("GET", bucket, key))
    elif len(sys.argv) == 4 and sys.argv[1] == "put":
        bucket, key = split_url(sys.argv[3])
        with open(sys.argv[2], "rb") as f:
            signed_request("PUT", bucket, key, f.read())
    else:
        sys.exit("usage: s3-object.py get s3://bucket/key <file> | put <file> s3://bucket/key")


if __name__ == "__main__":
    main()
