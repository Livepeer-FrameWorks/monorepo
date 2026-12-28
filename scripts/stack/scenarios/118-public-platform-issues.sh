#!/usr/bin/env bash
# stack-scenario: default
# tenant: qa
# concurrency: parallel
# services: bridge edge foghorn lookout
# staging: unsafe, publishes platform issues on the public status page, where they stay
. "$(dirname "$0")/../lib.sh"
need curl jq python3 || finish

work=$(mktemp -d "$STACK_STATE_DIR/platform-issues.XXXXXX")
admin="$BRIDGE_URL/v1/admin/platform-issues"
feed="$BRIDGE_URL/v1/status/incidents"
trap 'rm -f "$work/operator.cookies"' EXIT

jq -cn --argjson bot "$(bot_fields)" '{email:"operator@stack.test",password:"stack-operator-password"} + $bot' |
  curl -sf -m 20 -c "$work/operator.cookies" -o /dev/null -H 'Content-Type: application/json' --data-binary @- "$BRIDGE_URL/auth/login" ||
  { fail 'sign in as platform operator'; finish; }
operator_token=$(awk '$6=="access_token"{print $7}' "$work/operator.cookies" | tail -1)
[ -n "$operator_token" ] || { fail 'read operator fixture session'; finish; }

admin_ready() { curl -sf -m 4 -o /dev/null -H "Authorization: Bearer $operator_token" "$admin"; }
eventually 90 'Bridge can list issues with an authorized Lookout session' admin_ready || finish

new_id() { python3 -c 'import uuid; print(uuid.uuid4())'; }
save() {
  curl -sf -m 15 -H "Authorization: Bearer $operator_token" -H 'Content-Type: application/json' --data "$1" "$admin"
}
read_feed() { curl -sf -m 15 "$feed"; }

draft=$(jq -cn --arg request "$(new_id)" '{
  requestId:$request, internalReference:"private-fixture-reference",
  content:{kind:"known_issue",status:"identified",title:"Stack DVR issue",
    impactSummary:"Earlier recordings are unavailable.",message:"Recovery is underway.",
    scope:[{component:"dvr",region:"us",impact:"degraded"}]}}')
saved=$(save "$draft") || { fail 'create a platform issue draft'; finish; }
private_id=$(jq -er '.id' <<<"$saved") || { fail 'draft lacks operator ID'; finish; }
public_id=$(jq -er '.publicId' <<<"$saved") || { fail 'draft lacks public ID'; finish; }
check 'anonymous feed excludes drafts' json_has "$(read_feed)" "all(.open[]; .publicId != \"$public_id\")"
code=$(curl -s -m 10 -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(session_token)" "$admin")
check 'tenant session cannot read operator issues' test "$code" = 403

publish=$(jq -c --arg request "$(new_id)" --arg id "$private_id" --argjson version "$(jq '.version' <<<"$saved")" \
  '. + {requestId:$request,id:$id,expectedVersion:$version,publish:true}' <<<"$draft")
published=$(save "$publish") || { fail 'publish DVR issue'; finish; }
public=$(read_feed)
check 'public feed includes approved DVR and US impact' json_has "$public" ".open | any(.publicId == \"$public_id\" and .scope[0].region == \"us\" and .scope[0].component == \"dvr\")"
if [[ "$public" == *private-fixture-reference* || "$public" == *"$private_id"* ]]; then
  fail 'private issue details appeared in the public feed'
else
  pass 'operator identifiers and internal reference stay private'
fi

resolve=$(jq -c --arg request "$(new_id)" --argjson version "$(jq '.version' <<<"$published")" \
  '.requestId=$request | .expectedVersion=$version | .content.status="resolved" | .content.message="Recording recovery completed."' <<<"$publish")
save "$resolve" >/dev/null || { fail 'publish resolution'; finish; }
public=$(read_feed)
check 'public history shows the resolved recording issue' json_has "$public" \
  "all(.open[]; .publicId != \"$public_id\") and any(.recent[]; .publicId == \"$public_id\" and (.updates | length) == 2)"

finish
