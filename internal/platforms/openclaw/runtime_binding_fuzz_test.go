package openclaw

import (
	"encoding/json"
	"testing"
)

func FuzzRuntimeRecord(f *testing.F) {
	f.Add([]byte(`{"schema_version":1,"executable":"/fixture/openclaw","interpreter":"/fixture/node"}`))
	f.Add([]byte(`{"schema_version":1,"executable":"/fixture/openclaw","interpreter":null}`))
	f.Add([]byte(`{"schema_version":1,"schema_version":1}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		binding, err := decodeRuntime(raw)
		if err != nil {
			if err.Error() != "openclaw_cli_unavailable" {
				t.Fatal("decoder exposed raw error")
			}
			return
		}
		canonical, err := json.Marshal(binding)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeRuntime(canonical)
		if err != nil || decoded != binding {
			t.Fatal("runtime record failed canonical round trip")
		}
	})
}
