package mist

// ControllerIdentity names one running MistController. Mist answers every API
// request made without "minimal" with config.iid, an instance ID the controller
// draws at random when it starts, and config.version, the build's version and
// release. Either differing between two answers means the controller was
// restarted or replaced in between, which may have replaced the binaries whose
// capabilities it advertises.
type ControllerIdentity struct {
	InstanceID string
	Version    string
}

// ControllerIdentityFromResponse reads the controller's identity from an API
// response; it is the zero value when the response carries neither field.
func ControllerIdentityFromResponse(response map[string]any) ControllerIdentity {
	var id ControllerIdentity
	config, ok := response["config"].(map[string]any)
	if !ok {
		return id
	}
	if iid, ok := config["iid"].(string); ok {
		id.InstanceID = iid
	}
	if version, ok := config["version"].(string); ok {
		id.Version = version
	}
	return id
}

// Known reports whether the identity names a controller.
func (id ControllerIdentity) Known() bool {
	return id.InstanceID != "" || id.Version != ""
}
