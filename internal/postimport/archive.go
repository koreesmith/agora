package postimport

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Reading a Mastodon archive (AGORA-470). Mastodon's "Request your archive"
// gives a .tar.gz holding outbox.json, the member's own posts as ActivityPub
// activities, and media_attachments/, the files those posts attached.

const (
	maxArchiveBytes   = 2 << 30  // the upload
	maxExtractedBytes = 4 << 30  // what is kept from it
	maxDecompressed   = 16 << 30 // everything it expands to, kept or not
	maxExtractedFiles = 50000
	maxOutboxBytes    = 1 << 30
	activityPublic    = "https://www.w3.org/ns/activitystreams#Public"
)

// maxPosts is how many posts one archive may bring in. A variable so a test can
// lower it.
var maxPosts = 20000

// userError is a reason an archive was refused that is safe to show the member.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

var (
	errNotAnArchive = errors.New("That file is not a Mastodon archive. Use the .tar.gz file Mastodon gives you, or its outbox.json.")
	errTooLarge     = errors.New("That archive is too large to import.")
)

// extractArchive copies the two things an import needs out of the archive into
// dir: outbox.json, and the media files under dir/media. Nothing else is kept,
// and nothing is written outside dir: names are checked, and only plain files
// are extracted, never links.
func extractArchive(archivePath, dir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	head, _ := br.Peek(2)

	// A bare outbox.json is accepted too, for someone who has unpacked it.
	if len(head) == 2 && head[0] == '{' {
		return copyLimited(filepath.Join(dir, "outbox.json"), br, maxOutboxBytes)
	}
	if len(head) < 2 || head[0] != 0x1f || head[1] != 0x8b {
		return errNotAnArchive
	}
	gz, err := gzip.NewReader(br)
	if err != nil {
		return errNotAnArchive
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, maxDecompressed))

	var total int64
	files := 0
	sawOutbox := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if strings.Contains(err.Error(), "unexpected EOF") {
				return errTooLarge
			}
			return errNotAnArchive
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))

		if name == "outbox.json" || (strings.HasSuffix(name, "/outbox.json") && strings.Count(name, "/") == 1) {
			if err := copyLimited(filepath.Join(dir, "outbox.json"), tr, maxOutboxBytes); err != nil {
				return err
			}
			sawOutbox = true
			continue
		}
		if i := strings.Index(name, "media_attachments/"); i >= 0 {
			rel := name[i+len("media_attachments/"):]
			dest, ok := safeJoin(filepath.Join(dir, "media"), rel)
			if !ok {
				continue
			}
			files++
			if files > maxExtractedFiles || total+h.Size > maxExtractedBytes {
				return errTooLarge
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			if err := copyLimited(dest, tr, maxExtractedBytes-total); err != nil {
				return err
			}
			total += h.Size
		}
	}
	if !sawOutbox {
		return errNotAnArchive
	}
	return nil
}

// safeJoin joins rel under root and refuses anything that would land outside
// it: a name with .., an absolute path, or an empty one.
func safeJoin(root, rel string) (string, bool) {
	rel = path.Clean("/" + rel)[1:]
	if rel == "" || rel == "." || strings.Contains(rel, "..") {
		return "", false
	}
	dest := filepath.Join(root, filepath.FromSlash(rel))
	r, err := filepath.Rel(root, dest)
	if err != nil || strings.HasPrefix(r, "..") {
		return "", false
	}
	return dest, true
}

// copyLimited writes src to dest, failing if it is longer than limit bytes.
func copyLimited(dest string, src io.Reader, limit int64) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()
	n, err := io.Copy(out, io.LimitReader(src, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errTooLarge
	}
	return nil
}

// ── outbox.json ─────────────────────────────────────────────────────────────

type attachment struct {
	Path      string `json:"path"`       // relative to media/, "" if it could not be placed
	Name      string `json:"name"`       // the member's image description
	MediaType string `json:"media_type"` // image/jpeg, video/mp4, ...
}

// post is one status worth importing.
type post struct {
	SourceID    string
	Published   string
	ContentHTML string
	Summary     string
	Attachments []attachment
}

// strList decodes a JSON value that is a string or a list of strings, which is
// what ActivityStreams allows for to and cc.
type strList []string

func (l *strList) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*l = strList{one}
		return nil
	}
	var many []string
	if json.Unmarshal(b, &many) == nil {
		*l = strList(many)
	}
	return nil
}

func (l strList) public() bool {
	for _, v := range l {
		if v == activityPublic || v == "as:Public" || v == "Public" {
			return true
		}
	}
	return false
}

type rawNote struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Published string          `json:"published"`
	InReplyTo json.RawMessage `json:"inReplyTo"`
	Summary   *string         `json:"summary"`
	Content   string          `json:"content"`
	To        strList         `json:"to"`
	Attach    []struct {
		Type      string `json:"type"`
		MediaType string `json:"mediaType"`
		URL       string `json:"url"`
		Name      string `json:"name"`
	} `json:"attachment"`
}

type rawItem struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	To     strList         `json:"to"`
	Object json.RawMessage `json:"object"`
}

// parseOutbox streams outbox.json and calls keep for each status worth
// importing, and left for each one left out on purpose, with why. A very large
// outbox is never held in memory.
func parseOutbox(outboxPath string, keep func(post) error, left func(reason string)) error {
	f, err := os.Open(outboxPath)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(bufio.NewReaderSize(f, 1<<20))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errNotAnArchive
	}
	found := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return errNotAnArchive
		}
		if key != "orderedItems" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return errNotAnArchive
			}
			continue
		}
		found = true
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			return errNotAnArchive
		}
		for dec.More() {
			var it rawItem
			if err := dec.Decode(&it); err != nil {
				return errNotAnArchive
			}
			if err := classify(it, keep, left); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return errNotAnArchive
		}
	}
	if !found {
		return errNotAnArchive
	}
	return nil
}

func classify(it rawItem, keep func(post) error, left func(string)) error {
	switch it.Type {
	case "Announce":
		left("boost")
		return nil
	case "Create":
	default:
		return nil
	}
	var n rawNote
	if json.Unmarshal(it.Object, &n) != nil || n.ID == "" {
		left("unreadable")
		return nil
	}
	switch {
	case n.Type == "Question":
		left("poll")
	case n.Type != "Note":
		left("other")
	case len(n.InReplyTo) > 0 && string(n.InReplyTo) != "null":
		left("reply")
	case !n.To.public() && !it.To.public():
		left("not public")
	default:
		p := post{SourceID: n.ID, Published: n.Published, ContentHTML: n.Content}
		if n.Summary != nil {
			p.Summary = strings.TrimSpace(*n.Summary)
		}
		for _, a := range n.Attach {
			p.Attachments = append(p.Attachments, attachment{Path: mediaPath(a.URL), Name: a.Name, MediaType: a.MediaType})
		}
		return keep(p)
	}
	return nil
}

// mediaPath turns an attachment's address (a path inside the archive, or a full
// URL on the old server) into the path under media/ it was extracted to.
func mediaPath(u string) string {
	if i := strings.Index(u, "media_attachments/"); i >= 0 {
		rel := u[i+len("media_attachments/"):]
		if parsed, err := url.PathUnescape(rel); err == nil {
			rel = parsed
		}
		if q := strings.IndexAny(rel, "?#"); q >= 0 {
			rel = rel[:q]
		}
		return rel
	}
	return ""
}
