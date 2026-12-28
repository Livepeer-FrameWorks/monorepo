#!/usr/bin/env bash
# Prints the GOFLAGS that the Makefile and the scripts that call Go export: the caller's GOFLAGS plus -trimpath.
#
# Go's build cache keys a compiled package on its source directory unless -trimpath is set, so without it every
# worktree of this repository compiles and links the same code again. golangci-lint loads packages through the same
# build cache; its own cache stores module-relative paths and needs no flag.
#
# A GOFLAGS that already sets -trimpath, -trimpath=false included, is printed unchanged. A value stored with
# `go env -w GOFLAGS` is not read.
#
# With the flag, runtime.Caller and stack traces report import paths instead of file paths. Tests find their files
# with pkg/testutil/sourcedir or paths relative to the package directory.
set -euo pipefail

flags=${GOFLAGS:-}
case " $flags " in
  *" -trimpath "* | *" -trimpath="*) ;;
  *) flags="${flags:+$flags }-trimpath" ;;
esac
printf '%s\n' "$flags"
