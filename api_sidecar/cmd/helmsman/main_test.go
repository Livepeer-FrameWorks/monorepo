package main

import (
	"os"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/gin-gonic/gin"
)

// childPrograms are what the test binary runs in place of the tests when it is
// started with the named variable set to 1.
var childPrograms = map[string]func(){}

func TestMain(m *testing.M) {
	for name, run := range childPrograms {
		if os.Getenv(name) == "1" {
			run()
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func TestRegisterMistAdminRoutesDoesNotConflictWithProxyCatchAll(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()

	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("registerMistAdminRoutes panicked: %v", recovered)
		}
	}()
	registerMistAdminRoutes(r, "http://127.0.0.1:4242", logging.NewLogger())
}

func TestListenHostStripsIPv6Brackets(t *testing.T) {
	cases := map[string]string{
		"":            "",
		"127.0.0.1":   "127.0.0.1",
		"[::1]":       "::1",
		"::1":         "::1",
		" localhost ": "localhost",
	}
	for in, want := range cases {
		if got := listenHost(in); got != want {
			t.Errorf("listenHost(%q) = %q, want %q", in, got, want)
		}
	}
}
