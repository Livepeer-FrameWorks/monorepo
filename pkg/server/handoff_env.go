package server

import "os"

// A program that replaces itself in its own process passes its listening
// sockets on in an environment variable. That variable is a protocol between
// the two programs, not configuration.

// TakeHandoff returns the value the replaced program left in the variable
// called name, and removes it so that no child process receives it.
func TakeHandoff(name string) string {
	value := os.Getenv(name)
	_ = os.Unsetenv(name)
	return value
}

// EnvWithHandoff returns this process's environment with value in the variable
// called name, for the program that replaces it.
func EnvWithHandoff(name, value string) []string {
	return append(os.Environ(), name+"="+value)
}
