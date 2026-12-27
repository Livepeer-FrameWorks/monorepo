#!/usr/bin/env python3
"""Write a local file over one object of the stack S3 store, addressed by its
s3://bucket/key URL, as a fault fixture replaces stored media."""

import importlib.util
import os
import sys


def main():
    if len(sys.argv) != 3 or not sys.argv[1].startswith("s3://"):
        sys.exit("usage: s3-put-object.py <s3://bucket/key> <file>")
    bucket, _, key = sys.argv[1][len("s3://") :].partition("/")
    if not bucket or not key:
        sys.exit("the URL names no bucket and key")
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "s3-prefix-empty.py")
    spec = importlib.util.spec_from_file_location("s3_prefix_empty", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    with open(sys.argv[2], "rb") as f:
        module.signed_request("PUT", bucket, key, body=f.read())


if __name__ == "__main__":
    main()
