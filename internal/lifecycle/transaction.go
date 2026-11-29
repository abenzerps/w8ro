package lifecycle

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

const transactionLimit = 16 << 10

type transactionPrior struct {
	Lifecycle  w8runtime.LifecycleStatus `json:"lifecycle"`
	Enablement w8runtime.Enablement      `json:"enablement"`
}
type binaryRecord struct {
	SHA256   string `json:"sha256"`
	Version  string `json:"version"`
	Revision string `json:"revision"`
}
type installedRecord struct {
	SHA256   string `json:"sha256"`
	Version  string `json:"version"`
	Revision string `json:"revision"`
	Legacy   bool   `json:"legacy"`
}
type transaction struct {
	Schema    int              `json:"schema"`
	Prior     transactionPrior `json:"prior"`
	From      installedRecord  `json:"from"`
	To        binaryRecord     `json:"to"`
	Stage     string           `json:"stage"`
	StartedAt string           `json:"started_at"`
}

func encodeTransaction(record transaction) []byte {
	raw, _ := json.Marshal(record)
	return append(raw, '\n')
}
func decodeTransaction(raw []byte, platform string) (transaction, error) {
	var record transaction
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > transactionLimit || decoder.Decode(&record) != nil || !bytes.Equal(raw, encodeTransaction(record)) {
		return record, failure("recovery_required")
	}
	prior := w8runtime.StatusReport{Lifecycle: record.Prior.Lifecycle, Enablement: record.Prior.Enablement}
	stamp, err := time.Parse(time.RFC3339Nano, record.StartedAt)
	if record.Schema != 1 || !prior.Validate() || (platform == "linux/amd64" && !prior.Enablement.Validate()) || (platform == "darwin/arm64" && prior.Enablement != "") || err != nil || stamp.UTC().Format(time.RFC3339Nano) != record.StartedAt || !localfs.LifecycleStageName(record.Stage) || !validIdentity(Identity{record.From.Version, record.From.Revision}) || !validIdentity(Identity{record.To.Version, record.To.Revision}) || !validDigest(record.From.SHA256) || !validDigest(record.To.SHA256) || record.From.SHA256 == record.To.SHA256 {
		return record, failure("recovery_required")
	}
	return record, nil
}
func validDigest(value string) bool {
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == 32 && hex.EncodeToString(raw) == value
}
func digestValue(value string) [32]byte {
	var result [32]byte
	raw, _ := hex.DecodeString(value)
	copy(result[:], raw)
	return result
}
func digestText(value [32]byte) string { return fmt.Sprintf("%x", value) }
func (record installedRecord) binary() binaryRecord {
	return binaryRecord{record.SHA256, record.Version, record.Revision}
}
func (record binaryRecord) identity() Identity { return Identity{record.Version, record.Revision} }
