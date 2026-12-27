package dtsh

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
)

// TrackSpan is one track of an index with the media span Mist indexed for
// it: firstms and lastms in the input's media timeline.
type TrackSpan struct {
	Name    string
	Type    string
	Codec   string
	FirstMs int64
	LastMs  int64
}

// TrackSpansFile reads the tracks of the index at path.
func TrackSpansFile(path string) ([]TrackSpan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return TrackSpans(data)
}

// TrackSpans reads the tracks of a valid index in memory. Mist writes each
// track as a packed object whose type and codec are strings and whose firstms
// and lastms are packed integers (DTSC::Meta::send).
func TrackSpans(data []byte) ([]TrackSpan, error) {
	if err := Validate(data); err != nil {
		return nil, err
	}
	payload := data[8 : 8+int(binary.BigEndian.Uint32(data[4:8]))]
	var spans []TrackSpan
	_, err := forEachMember(payload, 0, func(key string, i int) error {
		if key != "tracks" {
			return nil
		}
		_, trackErr := forEachMember(payload, i, func(name string, j int) error {
			track := TrackSpan{Name: name}
			_, fieldErr := forEachMember(payload, j, func(field string, k int) error {
				switch field {
				case "type", "codec":
					if payload[k] != 0x02 {
						return fmt.Errorf("dtsh track %s %s is not a string", name, field)
					}
					end, err := skipPackedValue(payload, k)
					if err != nil {
						return err
					}
					if field == "type" {
						track.Type = string(payload[k+5 : end])
					} else {
						track.Codec = string(payload[k+5 : end])
					}
				case "firstms", "lastms":
					if payload[k] != 0x01 || k+9 > len(payload) {
						return fmt.Errorf("dtsh track %s %s is not an integer", name, field)
					}
					v := int64(binary.BigEndian.Uint64(payload[k+1 : k+9]))
					if field == "firstms" {
						track.FirstMs = v
					} else {
						track.LastMs = v
					}
				}
				return nil
			})
			if fieldErr != nil {
				return fieldErr
			}
			spans = append(spans, track)
			return nil
		})
		return trackErr
	})
	if err != nil {
		return nil, err
	}
	return spans, nil
}

// EndMs is where the longest of the tracks ends: the media span an index
// describes.
func EndMs(spans []TrackSpan) int64 {
	var end int64
	for _, span := range spans {
		end = max(end, span.LastMs)
	}
	return end
}

// forEachMember calls fn with the key and value offset of each member of the
// packed object at data[i] and returns the offset after the object.
func forEachMember(data []byte, i int, fn func(key string, valueAt int) error) (int, error) {
	if i >= len(data) || !isObjectMarker(data[i]) {
		return 0, errors.New("dtsh packed object missing")
	}
	i++
	for {
		if i+3 > len(data) {
			return 0, errors.New("dtsh object missing terminator")
		}
		if isObjectTerminator(data, i) {
			return i + 3, nil
		}
		keyLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		i += 2
		if keyLen == 0 || i+keyLen > len(data) {
			return 0, errors.New("dtsh object member key invalid")
		}
		key := string(data[i : i+keyLen])
		i += keyLen
		next, err := skipPackedValue(data, i)
		if err != nil {
			return 0, err
		}
		if err := fn(key, i); err != nil {
			return 0, err
		}
		i = next
	}
}
