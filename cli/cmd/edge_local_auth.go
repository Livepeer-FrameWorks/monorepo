package cmd

import "slices"

// edgeLocalAuthScript runs curl with the script's arguments and the edge's
// local secret, which Helmsman wants for every change on its management
// listener. Helmsman keeps the secret in its state directory (localauth.SecretFile
// in api_sidecar), where only its own account and root can read it: in the
// container, on Linux, and on macOS as a system or a user service.
//
// curl takes the secret from its standard input, so it is not in the process
// list. Without a secret the request goes out anyway, because a Helmsman that
// has none does not ask for it.
const edgeLocalAuthScript = `
files="/data/state/local-auth /var/lib/frameworks/helmsman/local-auth /usr/local/var/lib/frameworks/helmsman/local-auth"
secret=$(cat "$HELMSMAN_STATE_DIR/local-auth" $files "$HOME/.local/var/lib/frameworks/helmsman/local-auth" 2>/dev/null | head -n 1)
[ -n "$secret" ] || secret=$(sudo -n cat $files 2>/dev/null | head -n 1)
if [ -n "$secret" ]; then
  printf 'header = "Authorization: Bearer %s"\n' "$secret" | curl -K - "$@"
  exit
fi
curl "$@" && exit
status=$?
echo "Helmsman's local secret was not readable here. If this edge asks for it, run the command as root or as an account with passwordless sudo." >&2
exit "$status"
`

// edgeManagementCurl returns the command that sends curlArgs to Helmsman's
// management listener. Only a change needs the secret.
func edgeManagementCurl(curlArgs []string) (string, []string) {
	if !slices.Contains(curlArgs, "POST") {
		return "curl", curlArgs
	}
	return "sh", append([]string{"-c", edgeLocalAuthScript, "edge-local-auth"}, curlArgs...)
}
