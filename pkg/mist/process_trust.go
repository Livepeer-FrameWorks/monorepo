package mist

import (
	"encoding/json"
	"fmt"
)

// Processes a job or stream config may start. Mist runs MistProc<name> for
// any name it is given, including one that executes a command line.
var platformProcesses = map[string]bool{"AV": true, "Livepeer": true, "Thumbs": true}

// Options that make an allowed process read, write or send media elsewhere
// than the stream it is attached to. Platform configs never set them.
var redirectingProcessOptions = []string{"exec", "source", "sink", "custom_url", "access_token"}

// CheckProcessesConfig rejects a processes config that could do more than
// transcode and thumbnail its own stream. A node reports the config it adapted
// to its memory, and a requeued job hands that config to another node, so both
// Foghorn and the node about to run it check it. An empty config is valid.
func CheckProcessesConfig(processesJSON string) error {
	if processesJSON == "" {
		return nil
	}
	var processes []map[string]any
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		return fmt.Errorf("processes config is not a list of processes: %w", err)
	}
	for i, process := range processes {
		name, isString := process["process"].(string)
		if !isString || !platformProcesses[name] {
			return fmt.Errorf("processes config entry %d starts a process that is not allowed", i)
		}
		for _, option := range redirectingProcessOptions {
			if _, set := process[option]; set {
				return fmt.Errorf("processes config entry %d sets the option %q, which is not allowed", i, option)
			}
		}
	}
	return nil
}
