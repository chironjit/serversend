package vault

import (
	"encoding/json"
	"errors"
	"github.com/chironjit/serversend/shared/protocol"
)

// Binding is authenticated for every object. Kind separates key, metadata,
// index and chunk uses; Index binds objects to their exact ordered position.
type Binding struct {
	protocol.Scope
	FileID    protocol.ID
	VersionID protocol.ID
	Kind      string
	Index     int64
}

func (b Binding) Bytes() []byte { return aad([]any{Format, b}) }

type Metadata struct {
	SHA256     protocol.Digest  `json:"sha256"`
	Name       string           `json:"name"`
	Bytes      int64            `json:"bytes"`
	WrappedKey []byte           `json:"wrapped_key"`
	Chunks     []protocol.Chunk `json:"chunks"`
	// LinkTarget marks an empty file that stands for a symbolic link.
	LinkTarget string `json:"link_target,omitempty"`
}

func FileEnvelope(master, fileKey Key, m protocol.Manifest, name string, size int64, digest protocol.Digest) (*protocol.PrivateEnvelope, error) {
	return envelope(master, fileKey, m, Metadata{SHA256: digest, Name: name, Bytes: size})
}

// LinkEnvelope describes a symbolic link: an empty private file whose
// encrypted metadata carries the link target.
func LinkEnvelope(master, fileKey Key, m protocol.Manifest, name, target string) (*protocol.PrivateEnvelope, error) {
	if protocol.ValidateLinkTarget(target) != nil || len(m.Chunks) != 0 {
		return nil, errors.New("invalid private link")
	}
	return envelope(master, fileKey, m, Metadata{SHA256: emptySHA256, Name: name, LinkTarget: target})
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func envelope(master, fileKey Key, m protocol.Manifest, meta Metadata) (*protocol.PrivateEnvelope, error) {
	if protocol.ValidateName(meta.Name) != nil || meta.SHA256.Validate() != nil {
		return nil, errors.New("invalid private name")
	}
	b := Binding{Scope: m.Scope, FileID: m.FileID, VersionID: m.VersionID, Kind: "key"}
	meta.WrappedKey, meta.Chunks = Seal(master, fileKey[:], b.Bytes()), m.Chunks
	b.Kind = "manifest"
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	return &protocol.PrivateEnvelope{Format: Format, Payload: Seal(master, raw, b.Bytes())}, nil
}
func ReadMetadata(master Key, m protocol.Manifest) (Metadata, Key, error) {
	var meta Metadata
	if m.Private == nil || m.Private.Format != Format {
		return meta, Key{}, errors.New("unsupported private format")
	}
	b := Binding{Scope: m.Scope, FileID: m.FileID, VersionID: m.VersionID, Kind: "manifest"}
	plain, err := Open(master, m.Private.Payload, b.Bytes())
	if err != nil {
		return meta, Key{}, err
	}
	defer clear(plain)
	if err = json.Unmarshal(plain, &meta); err != nil {
		return meta, Key{}, err
	}
	a, _ := json.Marshal(meta.Chunks)
	c, _ := json.Marshal(m.Chunks)
	if string(a) != string(c) || protocol.ValidateName(meta.Name) != nil || meta.Bytes < 0 || meta.SHA256.Validate() != nil {
		return meta, Key{}, errors.New("private manifest mismatch")
	}
	if meta.LinkTarget != "" && (protocol.ValidateLinkTarget(meta.LinkTarget) != nil || meta.Bytes != 0 || len(meta.Chunks) != 0) {
		return meta, Key{}, errors.New("private manifest mismatch")
	}
	b.Kind = "key"
	k, err := keyFrom(Open(master, meta.WrappedKey, b.Bytes()))
	return meta, k, err
}
