#!/usr/bin/env bash
# stack-scenario: manual
# staging: safe
# tenant: qa
# concurrency: parallel heavy
# services: chandler edge
# Scenario 04 with a chapter long enough for its finalize to run at the full
# processing speed: its stream saves 1800 s fixed chapters through the public
# API (CHAPTER_SECONDS), the staging chapter length, on any target and tenant
# plan, and 04 asserts a whole chapter of that length. Fixed chapters do not
# depend on the live rewind window, so the stack slot's 120 s window does not
# shorten it. Thumbs composes its sprite on a wall-clock interval, so at that
# speed the recorder catches up on a long stretch of source in one go and the
# buffer pauses the feed for longer than a reader's 25 s data wait. Thumbs must read on through every pause, and the chapter must finalize
# at full length with its thumbnails.
# Catches: the staging rc6 loss of a 30-minute chapter, where Thumbs gave up on
# data the paused feed withheld ("EOP: data wait timeout"), the recorder then
# waited on Thumbs' JPEG lookahead while the feed ran to the end, and the
# finalize stalled until Helmsman failed it, on every retry.
. "$(dirname "$0")/../lib.sh"

LONG_SINCE=$(utc_now)
CHAPTER_SECONDS=1800 bash "$(dirname "$0")/04-recording.sh"
case $? in
  0) ;;
  2) blocked "the 1800 s chapter run of scenario 04 was blocked" ;;
  *) fail "the 1800 s chapter run of scenario 04 failed" ;;
esac
no_thumbs_data_timeout() { log_absent "$LONG_SINCE" "MistProcThumbs.*EOP: data wait timeout" edge; }
check "Thumbs never gave up on data a paused finalize feed withheld" no_thumbs_data_timeout
finish
