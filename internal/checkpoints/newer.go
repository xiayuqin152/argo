package checkpoints

import (
	"encoding/json"
	"reflect"
	"strings"
)

// After a rollback (BG21-03) this loomd reads checkpoints a newer one wrote.
// Members it does not declare are kept as they are and written back (D68:
// data it cannot read is not defaulted away). They say nothing about
// retention, since a member is also unknown once a field is deleted
// (BG48-01): Pinned and the file's schema version do (checkpoints.go).

// unknownFields are the JSON members of one object this loomd does not know.
type unknownFields map[string]json.RawMessage

type (
	repoJSON       Repo
	checkpointJSON Checkpoint
)

var (
	repoKeys       = jsonKeys(reflect.TypeOf(repoJSON{}))
	checkpointKeys = jsonKeys(reflect.TypeOf(checkpointJSON{}))
)

// jsonKeys are the member names encoding/json uses for t's fields.
func jsonKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		keys[name] = true
	}
	return keys
}

func splitUnknown(b []byte, known map[string]bool) (unknownFields, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	var out unknownFields
	for k, v := range all {
		if !known[k] {
			if out == nil {
				out = unknownFields{}
			}
			out[k] = v
		}
	}
	return out, nil
}

func joinUnknown(b []byte, extra unknownFields) ([]byte, error) {
	if len(extra) == 0 {
		return b, nil
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	for k, v := range extra {
		all[k] = v
	}
	return json.Marshal(all)
}

func (r *Repo) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, (*repoJSON)(r)); err != nil {
		return err
	}
	var err error
	r.unknown, err = splitUnknown(b, repoKeys)
	return err
}

func (r Repo) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(repoJSON(r))
	if err != nil {
		return nil, err
	}
	return joinUnknown(b, r.unknown)
}

func (c *Checkpoint) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, (*checkpointJSON)(c)); err != nil {
		return err
	}
	var err error
	c.unknown, err = splitUnknown(b, checkpointKeys)
	return err
}

func (c Checkpoint) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(checkpointJSON(c))
	if err != nil {
		return nil, err
	}
	return joinUnknown(b, c.unknown)
}
