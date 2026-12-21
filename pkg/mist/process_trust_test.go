package mist

import "testing"

func TestCheckProcessesConfig(t *testing.T) {
	for _, config := range []string{
		"", "[]", "null",
		`[{"process":"AV","codec":"H264","resolution":"0x720","bitrate":2000000,"track_inhibit":"video=<1280x720"}]`,
		`[{"process":"Thumbs","track_select":"video=lowres"}]`,
		`[{"process":"Livepeer","hardcoded_broadcasters":"[{\"address\":\"https://gateway.example\"}]","job_token":"t","target_profiles":[{"name":"720p"}]}]`,
	} {
		if err := CheckProcessesConfig(config); err != nil {
			t.Errorf("CheckProcessesConfig(%s) = %v, want nil", config, err)
		}
	}
	for _, config := range []string{
		`{"process":"AV"}`, `not json`, `[{}]`, `[{"process":7}]`, `[{"codec":"H264"}]`,
		`[{"process":"MKVExec","exec":"/bin/sh -c id"}]`,
		`[{"process":"AV","codec":"H264"},{"process":"FFMPEG"}]`,
		`[{"process":"../../tmp/x"}]`,
		`[{"process":"AV","exec":"id"}]`,
		`[{"process":"AV","codec":"H264","sink":"live+someone-else"}]`,
		`[{"process":"Thumbs","source":"live+someone-else"}]`,
		`[{"process":"Livepeer","custom_url":"http://attacker.example"}]`,
	} {
		if err := CheckProcessesConfig(config); err == nil {
			t.Errorf("CheckProcessesConfig(%s) = nil, want an error", config)
		}
	}
}
