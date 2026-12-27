package dtsh

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// VersionFile reads the version a valid index stores in the given field of its
// inputLocalVars. An index without the field predates its versioning: 0.
func VersionFile(path, field string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return Version(data, field)
}

// Version is VersionFile for an index in memory.
func Version(data []byte, field string) (int64, error) {
	if err := Validate(data); err != nil {
		return 0, err
	}
	payload := data[8 : 8+int(binary.BigEndian.Uint32(data[4:8]))]
	// Mist stores inputLocalVars as a JSON string, and omits it when empty.
	raw, found, err := stringMember(payload, "inputLocalVars")
	if err != nil || !found || len(raw) == 0 {
		return 0, err
	}
	var vars map[string]json.RawMessage
	if err := json.Unmarshal(raw, &vars); err != nil {
		return 0, fmt.Errorf("dtsh inputLocalVars: %w", err)
	}
	value, found := vars[field]
	if !found {
		return 0, nil
	}
	var version int64
	if err := json.Unmarshal(value, &version); err != nil {
		return 0, fmt.Errorf("dtsh %s: %w", field, err)
	}
	return version, nil
}

// stringMember returns a string member of the packed object that data starts with.
func stringMember(data []byte, member string) (value []byte, found bool, err error) {
	if len(data) == 0 || !isObjectMarker(data[0]) {
		return nil, false, errors.New("dtsh payload is not a packed object")
	}
	for i := 1; ; {
		if i+3 > len(data) {
			return nil, false, errors.New("dtsh object missing terminator")
		}
		if isObjectTerminator(data, i) {
			return nil, false, nil
		}
		keyLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		i += 2
		if keyLen == 0 || i+keyLen > len(data) {
			return nil, false, errors.New("dtsh object member key invalid")
		}
		key := string(data[i : i+keyLen])
		i += keyLen
		next, skipErr := skipPackedValue(data, i)
		if skipErr != nil {
			return nil, false, skipErr
		}
		if key == member {
			if data[i] != 0x02 {
				return nil, false, fmt.Errorf("dtsh %s is not a string", member)
			}
			return data[i+5 : next], true, nil
		}
		i = next
	}
}
