package mediakeys

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

type fakeAPIError struct{ code string }

func (e fakeAPIError) Error() string     { return e.code }
func (e fakeAPIError) ErrorCode() string { return e.code }

type fakeResponseError struct {
	status int
	err    error
}

func (e fakeResponseError) Error() string       { return fmt.Sprintf("status %d: %v", e.status, e.err) }
func (e fakeResponseError) Unwrap() error       { return e.err }
func (e fakeResponseError) HTTPStatusCode() int { return e.status }

func TestStoreRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"deadline", context.DeadlineExceeded, false},
		{"transport", errors.New("connection reset"), false},
		{"response without an API error", fakeResponseError{403, errors.New("cut off")}, false},
		{"denied", fakeResponseError{403, fakeAPIError{"AccessDenied"}}, true},
		{"missing bucket", fakeResponseError{404, fakeAPIError{"NoSuchBucket"}}, true},
		{"denied without a status", fakeAPIError{"AccessDenied"}, true},
		{"server error", fakeResponseError{500, fakeAPIError{"Unknown"}}, false},
		{"internal error", fakeResponseError{500, fakeAPIError{"InternalError"}}, false},
		{"slow down", fakeResponseError{503, fakeAPIError{"SlowDown"}}, false},
		{"too many requests", fakeResponseError{429, fakeAPIError{"Unknown"}}, false},
		{"request timeout", fakeResponseError{400, fakeAPIError{"RequestTimeout"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.err
			if err != nil {
				err = fmt.Errorf("store request: %w", err)
			}
			if got := StoreRefused(err); got != tc.want {
				t.Fatalf("StoreRefused(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
}
