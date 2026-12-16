package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/source"
	"github.com/chironjit/serversend/shared/vault"
)

// LinksUnsupportedReason skips a link that the server or this platform
// cannot store as a link.
const LinksUnsupportedReason = "Symbolic link skipped; this server or device cannot store links"

// linksQuery asks the server to describe stored symbolic links as link
// entries. Servers from before link support ignore the parameter.
const linksQuery = "&links=1"

// SupportsLinks reports whether a symbolic link can be uploaded as a link
// from this device to this server. Otherwise links are skipped.
func (c *Client) SupportsLinks(ctx context.Context) bool {
	if !source.LinksSupported {
		return false
	}
	if _, err := c.transferLimits(ctx); err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.links
}

// UploadLink stores the symbolic link at path as a link: an empty file
// version carrying the target text exactly as it is on disk. The link is
// never followed and no contents are read. A link already stored with the
// same target is left as it is. Private links keep their name and target in
// the encrypted metadata.
func (c *Client) UploadLink(ctx context.Context, path string, parent protocol.ID, private bool) (err error) {
	account, signedIn := c.Account()
	if !signedIn {
		return api.Error{Code: api.AuthenticationRequired, Message: "Sign in before uploading"}
	}
	var limits protocol.TransferLimits
	if err = retryTransfer(ctx, func() error { var e error; limits, e = c.transferLimits(ctx); return e }); err != nil {
		return err
	}
	if !c.SupportsLinks(ctx) {
		return &source.SkipError{Path: path, Reason: LinksUnsupportedReason}
	}
	name := filepath.Base(path)
	if protocol.ValidateName(name) != nil {
		return fmt.Errorf("%q cannot be used as a file name on the server", name)
	}
	target, err := source.ReadLink(path)
	if errors.Is(err, source.ErrNotLink) {
		return ErrSourceChanged
	}
	if err != nil {
		return err
	}
	if protocol.ValidateLinkTarget(target) != nil {
		return &source.SkipError{Path: path, Reason: "Symbolic link skipped; its target is too long or is not valid text"}
	}
	manifest := protocol.Manifest{SchemaVersion: protocol.ManifestVersion1, Scope: protocol.Scope{ServerID: account.ServerID, AccountID: account.AccountID}, FileID: randomID(), VersionID: randomID(), Mode: protocol.Standard, Chunks: []protocol.Chunk{}, Standard: &protocol.StandardMetadata{Name: name, LinkTarget: target}}
	expected := protocol.Revision("0")
	if private {
		k, err := c.VaultKey()
		if err != nil {
			return err
		}
		defer clear(k[:])
		stored := false
		for cursor := api.Cursor(""); ; {
			page, err := c.CatalogFolderPage(ctx, parent, cursor)
			if err != nil {
				return err
			}
			for _, entry := range page.Entries {
				if entry.Mode != protocol.Private {
					continue
				}
				existing, existingTarget, err := c.PrivateNameAndLink(ctx, entry)
				if err != nil {
					return err
				}
				if existing != name {
					continue
				}
				if entry.Kind == api.Directory {
					return errors.New("private folder uses this name")
				}
				if expected != "0" {
					return errors.New("duplicate private names; resolve by choosing or removing an opaque entry")
				}
				manifest.FileID, expected, stored = entry.ID, entry.HeadRevision, existingTarget == target
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
		if stored {
			return nil
		}
		fileKey := vault.RandomKey()
		defer clear(fileKey[:])
		manifest.Mode, manifest.Standard = protocol.Private, nil
		if manifest.Private, err = vault.LinkEnvelope(k, fileKey, manifest, name, target); err != nil {
			return err
		}
	} else {
		existing, err := c.findUploadTarget(ctx, parent, name)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.Kind == api.Link && existing.Standard.LinkTarget == target {
				return nil
			}
			manifest.FileID, expected = existing.ID, existing.HeadRevision
		}
	}
	if err = manifest.Validate(limits, vault.Formats); err != nil {
		return err
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if int64(len(body)) > limits.MaxManifestBytes {
		return fmt.Errorf("%q is larger than this server version accepts", name)
	}
	checkpoint := UploadCheckpoint{Manifest: manifest, Intent: api.CreateUploadRequest{ParentID: parent, FileID: manifest.FileID, VersionID: manifest.VersionID, Mode: manifest.Mode, ExpectedHead: expected, ManifestBytes: int64(len(body))}, IdempotencyKey: string(randomID())}
	unsaved := func(*UploadCheckpoint) error { return nil }
	if err = c.admitCheckpoint(ctx, &checkpoint, unsaved); err != nil {
		return err
	}
	// A link has nothing to resume: an interrupted attempt is released and
	// the next attempt recognises a link that was stored after all.
	if _, err = c.finalizeCheckpoint(ctx, &checkpoint, unsaved); err != nil && checkpoint.Result == nil {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.CancelUpload(release, checkpoint.UploadID)
	}
	return err
}

// LinkRefusal explains why a stored link target is not recreated on this
// device, or returns "". A target is only text chosen by whoever uploaded
// it, so a link is recreated only when it is relative and stays inside the
// restored folder: any ".." comes first and climbs at most depth
// directories (the link's depth below the restored root), and every other
// component is an ordinary name that is safe on all supported platforms.
// Because ".." never follows a name, resolution cannot leave the root
// through another restored link either.
func LinkRefusal(target string, depth int) string {
	if !source.LinksSupported {
		return "symbolic links are not recreated on this platform"
	}
	if protocol.ValidateLinkTarget(target) != nil {
		return "its target is not valid text"
	}
	if strings.HasPrefix(target, "/") {
		return "its target is an absolute path"
	}
	named := false
	for _, part := range strings.Split(target, "/") {
		switch part {
		case ".":
		case "..":
			if named {
				return "its target is not a plain relative path"
			}
			if depth--; depth < 0 {
				return "its target is outside the restored folder"
			}
		default:
			if ValidateRestoreName(part) != nil {
				return "its target is absolute or cannot be used safely on every supported platform"
			}
			named = true
		}
	}
	return ""
}

// restoreLink recreates a stored link as name inside root, the opened
// directory of destination. It never follows or writes through an existing
// entry: an existing link or file is replaced as a directory entry, and
// only under the replace policy.
func restoreLink(root *os.Root, name, destination, linkRoot, target, policy string) error {
	relative, err := filepath.Rel(linkRoot, filepath.Dir(destination))
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("restored link is outside its restore folder")
	}
	depth := 0
	if relative != "." {
		depth = strings.Count(relative, string(filepath.Separator)) + 1
	}
	if reason := LinkRefusal(target, depth); reason != "" {
		return &source.SkipError{Path: destination, Reason: "Symbolic link not restored; " + reason}
	}
	if err := rejectRestoreAlias(root, name); err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if current, e := root.Readlink(name); e == nil && current == target {
				return nil // already restored
			}
		}
		switch {
		case policy == "skip":
			return &source.SkipError{Path: destination, Reason: "Existing file skipped"}
		case policy == "fail":
			return ErrDestinationExists
		case info.Mode()&os.ModeSymlink == 0 && !info.Mode().IsRegular():
			return errors.New("restore destination is a directory or special file")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if policy == "replace" {
		temporary := ".serversend-" + string(randomID()) + ".tmp"
		if err := root.Symlink(target, temporary); err != nil {
			return err
		}
		if err := root.Rename(temporary, name); err != nil {
			_ = root.Remove(temporary)
			return err
		}
	} else if err := root.Symlink(target, name); err != nil {
		if !os.IsExist(err) {
			return err
		}
		if policy == "skip" {
			return &source.SkipError{Path: destination, Reason: "Existing file skipped"}
		}
		return ErrDestinationExists
	}
	return syncRestoreDirectory(root)
}
