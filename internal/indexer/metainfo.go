package indexer

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrInvalidTorrent indicates malformed or incomplete .torrent metainfo.
	ErrInvalidTorrent = errors.New("invalid torrent metainfo")
	// ErrInvalidMagnet indicates a malformed or unsupported magnet URI.
	ErrInvalidMagnet = errors.New("invalid magnet uri")
)

// TorrentFile describes a single file entry inside a .torrent metainfo file.
type TorrentFile struct {
	Path   string `json:"path"`
	Length int64  `json:"length"`
}

// TorrentMeta holds parsed metadata and cryptographic infohashes from a .torrent file.
type TorrentMeta struct {
	InfoHash        string        `json:"infoHash"`
	InfoHashV1      string        `json:"infoHashV1,omitempty"`
	InfoHashV2      string        `json:"infoHashV2,omitempty"`
	InfoHashV2Trunc string        `json:"infoHashV2Trunc,omitempty"`
	Name            string        `json:"name"`
	TotalSize       int64         `json:"totalSize"`
	Files           []TorrentFile `json:"files,omitempty"`
	Trackers        []string      `json:"trackers,omitempty"`
	Private         bool          `json:"private"`
	CreationDate    time.Time     `json:"creationDate,omitempty"`
	Comment         string        `json:"comment,omitempty"`
	CreatedBy       string        `json:"createdBy,omitempty"`
}

// MagnetMeta holds parsed metadata and infohashes from a magnet: URI.
type MagnetMeta struct {
	RawURI          string   `json:"rawUri"`
	InfoHash        string   `json:"infoHash"`
	InfoHashV1      string   `json:"infoHashV1,omitempty"`
	InfoHashV2      string   `json:"infoHashV2,omitempty"`
	InfoHashV2Trunc string   `json:"infoHashV2Trunc,omitempty"`
	DisplayName     string   `json:"displayName,omitempty"`
	Trackers        []string `json:"trackers,omitempty"`
	ExactLength     int64    `json:"exactLength,omitempty"`
}

// ParseTorrent parses a bencoded .torrent file, supporting v1, v2 (BEP 52), and hybrid torrents.
func ParseTorrent(data []byte) (*TorrentMeta, error) {
	root, err := decodeBencodeNode(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	if root.kind != bencodeKindDict {
		return nil, fmt.Errorf("%w: root must be a dictionary", ErrInvalidTorrent)
	}

	infoNode, ok := root.lookup("info")
	if !ok || infoNode.kind != bencodeKindDict {
		return nil, fmt.Errorf("%w: missing or invalid info dictionary", ErrInvalidTorrent)
	}

	name, err := extractTorrentName(infoNode)
	if err != nil {
		return nil, err
	}

	meta := &TorrentMeta{
		Name:     name,
		Trackers: extractTorrentTrackers(root),
	}

	if privNode, ok := infoNode.lookup("private"); ok && privNode.kind == bencodeKindInt && privNode.num == 1 {
		meta.Private = true
	}
	if tsNode, ok := root.lookup("creation date"); ok && tsNode.kind == bencodeKindInt && tsNode.num > 0 {
		meta.CreationDate = time.Unix(tsNode.num, 0).UTC()
	}
	if commentNode, ok := root.lookup("comment"); ok && commentNode.kind == bencodeKindBytes {
		meta.Comment = string(commentNode.bytes)
	}
	if createdByNode, ok := root.lookup("created by"); ok && createdByNode.kind == bencodeKindBytes {
		meta.CreatedBy = string(createdByNode.bytes)
	}

	piecesNode, hasPieces := infoNode.lookup("pieces")
	if hasPieces {
		if piecesNode.kind != bencodeKindBytes || len(piecesNode.bytes)%sha1.Size != 0 {
			return nil, fmt.Errorf("%w: invalid v1 pieces field", ErrInvalidTorrent)
		}
		sum := sha1.Sum(infoNode.raw)
		meta.InfoHashV1 = hex.EncodeToString(sum[:])
	}

	hasV2 := false
	if mvNode, ok := infoNode.lookup("meta version"); ok {
		if mvNode.kind != bencodeKindInt {
			return nil, fmt.Errorf("%w: meta version must be an integer", ErrInvalidTorrent)
		}
		switch mvNode.num {
		case 1:
		case 2:
			hasV2 = true
		default:
			return nil, fmt.Errorf("%w: unsupported meta version %d", ErrInvalidTorrent, mvNode.num)
		}
	}

	fileTreeNode, hasFileTree := infoNode.lookup("file tree")
	if hasFileTree {
		if fileTreeNode.kind != bencodeKindDict {
			return nil, fmt.Errorf("%w: file tree must be a dictionary", ErrInvalidTorrent)
		}
		hasV2 = true
	}

	if hasV2 {
		if !hasFileTree {
			return nil, fmt.Errorf("%w: v2 torrent missing file tree", ErrInvalidTorrent)
		}
		sum := sha256.Sum256(infoNode.raw)
		meta.InfoHashV2 = hex.EncodeToString(sum[:])
		meta.InfoHashV2Trunc = meta.InfoHashV2[:40]
	}

	if !hasPieces && !hasV2 {
		return nil, fmt.Errorf("%w: info dictionary is neither v1 nor v2", ErrInvalidTorrent)
	}

	if hasFileTree {
		files, total, err := parseV2FileTree(fileTreeNode, "")
		if err != nil {
			return nil, err
		}
		meta.Files = files
		meta.TotalSize = total
	}

	_, hasV1Files := infoNode.lookup("files")
	_, hasV1Length := infoNode.lookup("length")
	if hasPieces || hasV1Files || hasV1Length {
		files, total, err := parseV1Files(infoNode, name)
		if err != nil {
			return nil, err
		}
		if !hasFileTree {
			meta.Files = files
			meta.TotalSize = total
		}
	}

	if meta.InfoHashV1 != "" {
		meta.InfoHash = meta.InfoHashV1
	} else {
		meta.InfoHash = meta.InfoHashV2
	}

	return meta, nil
}

func extractTorrentName(infoNode bencodeNode) (string, error) {
	var preferred string
	for _, key := range []string{"name.utf-8", "name"} {
		n, ok := infoNode.lookup(key)
		if !ok {
			continue
		}
		if n.kind != bencodeKindBytes {
			return "", fmt.Errorf("%w: %s must be a byte string", ErrInvalidTorrent, key)
		}
		name := string(n.bytes)
		if name == "" {
			continue
		}
		if err := validatePathSegment(name); err != nil {
			return "", err
		}
		if preferred == "" {
			preferred = name
		}
	}
	if preferred == "" {
		return "", fmt.Errorf("%w: missing info.name", ErrInvalidTorrent)
	}
	return preferred, nil
}

func extractTorrentTrackers(root bencodeNode) []string {
	var trackers []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		tr := strings.TrimSpace(raw)
		if tr == "" {
			return
		}
		if _, ok := seen[tr]; ok {
			return
		}
		seen[tr] = struct{}{}
		trackers = append(trackers, tr)
	}

	if ann, ok := root.lookup("announce"); ok && ann.kind == bencodeKindBytes {
		add(string(ann.bytes))
	}
	if annList, ok := root.lookup("announce-list"); ok && annList.kind == bencodeKindList {
		for _, tier := range annList.list {
			if tier.kind != bencodeKindList {
				continue
			}
			for _, item := range tier.list {
				if item.kind == bencodeKindBytes {
					add(string(item.bytes))
				}
			}
		}
	}
	return trackers
}

func parseV1Files(infoNode bencodeNode, name string) ([]TorrentFile, int64, error) {
	filesNode, hasFiles := infoNode.lookup("files")
	lenNode, hasLength := infoNode.lookup("length")

	if hasFiles && hasLength {
		return nil, 0, fmt.Errorf("%w: info dictionary cannot contain both length and files", ErrInvalidTorrent)
	}
	if hasLength {
		if lenNode.kind != bencodeKindInt || lenNode.num < 0 {
			return nil, 0, fmt.Errorf("%w: invalid info.length", ErrInvalidTorrent)
		}
		return []TorrentFile{{Path: name, Length: lenNode.num}}, lenNode.num, nil
	}
	if !hasFiles {
		return nil, 0, fmt.Errorf("%w: missing info.length or info.files", ErrInvalidTorrent)
	}
	if filesNode.kind != bencodeKindList {
		return nil, 0, fmt.Errorf("%w: info.files must be a list", ErrInvalidTorrent)
	}

	files := make([]TorrentFile, 0, len(filesNode.list))
	var total int64
	for _, entry := range filesNode.list {
		if entry.kind != bencodeKindDict {
			return nil, 0, fmt.Errorf("%w: info.files entry must be a dictionary", ErrInvalidTorrent)
		}
		fLenNode, ok := entry.lookup("length")
		if !ok || fLenNode.kind != bencodeKindInt || fLenNode.num < 0 {
			return nil, 0, fmt.Errorf("%w: invalid file length in info.files", ErrInvalidTorrent)
		}
		var selectedPath string
		for _, key := range []string{"path.utf-8", "path"} {
			pathNode, ok := entry.lookup(key)
			if !ok {
				continue
			}
			if pathNode.kind != bencodeKindList || len(pathNode.list) == 0 {
				return nil, 0, fmt.Errorf("%w: missing or invalid file %s in info.files", ErrInvalidTorrent, key)
			}
			segments := make([]string, 0, len(pathNode.list))
			for _, segNode := range pathNode.list {
				if segNode.kind != bencodeKindBytes {
					return nil, 0, fmt.Errorf("%w: file path segment must be a byte string", ErrInvalidTorrent)
				}
				seg := string(segNode.bytes)
				if err := validatePathSegment(seg); err != nil {
					return nil, 0, err
				}
				segments = append(segments, seg)
			}
			if selectedPath == "" {
				selectedPath = strings.Join(segments, "/")
			}
		}
		if selectedPath == "" {
			return nil, 0, fmt.Errorf("%w: missing or invalid file path in info.files", ErrInvalidTorrent)
		}
		files = append(files, TorrentFile{
			Path:   selectedPath,
			Length: fLenNode.num,
		})
		total += fLenNode.num
	}
	return files, total, nil
}

func parseV2FileTree(node bencodeNode, prefix string) ([]TorrentFile, int64, error) {
	if node.kind != bencodeKindDict {
		return nil, 0, fmt.Errorf("%w: file tree node must be a dictionary", ErrInvalidTorrent)
	}

	var files []TorrentFile
	var total int64

	for _, entry := range node.dict {
		if entry.key == "" {
			if entry.value.kind != bencodeKindDict {
				return nil, 0, fmt.Errorf("%w: file tree metadata must be a dictionary", ErrInvalidTorrent)
			}
			if prefix == "" {
				return nil, 0, fmt.Errorf("%w: file tree root cannot be a file", ErrInvalidTorrent)
			}
			lenNode, ok := entry.value.lookup("length")
			if !ok || lenNode.kind != bencodeKindInt || lenNode.num < 0 {
				return nil, 0, fmt.Errorf("%w: invalid length in file tree for %q", ErrInvalidTorrent, prefix)
			}
			if rootNode, ok := entry.value.lookup("pieces root"); ok {
				if rootNode.kind != bencodeKindBytes || len(rootNode.bytes) != sha256.Size {
					return nil, 0, fmt.Errorf("%w: invalid pieces root in file tree for %q", ErrInvalidTorrent, prefix)
				}
			}
			files = append(files, TorrentFile{
				Path:   prefix,
				Length: lenNode.num,
			})
			total += lenNode.num
			continue
		}

		if err := validatePathSegment(entry.key); err != nil {
			return nil, 0, err
		}
		nextPath := entry.key
		if prefix != "" {
			nextPath = prefix + "/" + entry.key
		}
		subFiles, subTotal, err := parseV2FileTree(entry.value, nextPath)
		if err != nil {
			return nil, 0, err
		}
		files = append(files, subFiles...)
		total += subTotal
	}

	return files, total, nil
}

func validatePathSegment(seg string) error {
	if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "/\\") {
		return fmt.Errorf("%w: invalid path segment %q", ErrInvalidTorrent, seg)
	}
	return nil
}

// ParseMagnet parses a magnet: URI into normalized v1/v2 infohashes, display name, trackers, and length.
func ParseMagnet(rawURI string) (*MagnetMeta, error) {
	trimmed := strings.TrimSpace(rawURI)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty URI", ErrInvalidMagnet)
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMagnet, err)
	}
	if !strings.EqualFold(u.Scheme, "magnet") {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidMagnet, u.Scheme)
	}

	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid query string: %v", ErrInvalidMagnet, err)
	}

	meta := &MagnetMeta{
		RawURI: trimmed,
	}

	for _, xt := range q["xt"] {
		lowerXT := strings.ToLower(strings.TrimSpace(xt))
		switch {
		case strings.HasPrefix(lowerXT, "urn:btih:"):
			hashPart := strings.TrimSpace(xt[len("urn:btih:"):])
			v1, err := normalizeBTIH(hashPart)
			if err != nil {
				return nil, err
			}
			meta.InfoHashV1 = v1
		case strings.HasPrefix(lowerXT, "urn:btmh:"):
			hashPart := strings.TrimSpace(xt[len("urn:btmh:"):])
			v2, err := normalizeBTMH(hashPart)
			if err != nil {
				return nil, err
			}
			meta.InfoHashV2 = v2
			meta.InfoHashV2Trunc = v2[:40]
		}
	}

	if meta.InfoHashV1 == "" && meta.InfoHashV2 == "" {
		return nil, fmt.Errorf("%w: missing btih or btmh xt parameter", ErrInvalidMagnet)
	}
	if meta.InfoHashV1 != "" {
		meta.InfoHash = meta.InfoHashV1
	} else {
		meta.InfoHash = meta.InfoHashV2
	}

	for _, dn := range q["dn"] {
		if dn != "" {
			meta.DisplayName = dn
			break
		}
	}

	seenTrackers := make(map[string]struct{})
	for _, tr := range q["tr"] {
		tr = strings.TrimSpace(tr)
		if tr == "" {
			continue
		}
		if _, ok := seenTrackers[tr]; ok {
			continue
		}
		seenTrackers[tr] = struct{}{}
		meta.Trackers = append(meta.Trackers, tr)
	}

	if xlRaw := strings.TrimSpace(q.Get("xl")); xlRaw != "" {
		xl, err := strconv.ParseInt(xlRaw, 10, 64)
		if err != nil || xl < 0 {
			return nil, fmt.Errorf("%w: invalid exact length %q", ErrInvalidMagnet, xlRaw)
		}
		meta.ExactLength = xl
	}

	return meta, nil
}

func normalizeBTIH(raw string) (string, error) {
	switch len(raw) {
	case 40:
		decoded, err := hex.DecodeString(raw)
		if err != nil || len(decoded) != sha1.Size {
			return "", fmt.Errorf("%w: invalid hex btih %q", ErrInvalidMagnet, raw)
		}
		return strings.ToLower(raw), nil
	case 32:
		decoder := base32.StdEncoding.WithPadding(base32.NoPadding)
		decoded, err := decoder.DecodeString(strings.ToUpper(raw))
		if err != nil || len(decoded) != sha1.Size {
			return "", fmt.Errorf("%w: invalid base32 btih %q", ErrInvalidMagnet, raw)
		}
		return hex.EncodeToString(decoded), nil
	default:
		return "", fmt.Errorf("%w: unsupported btih length %d", ErrInvalidMagnet, len(raw))
	}
}

func normalizeBTMH(raw string) (string, error) {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "1220") || len(lower) != 68 {
		return "", fmt.Errorf("%w: invalid btmh multihash %q", ErrInvalidMagnet, raw)
	}
	digestHex := lower[4:]
	decoded, err := hex.DecodeString(digestHex)
	if err != nil || len(decoded) != sha256.Size {
		return "", fmt.Errorf("%w: invalid btmh hex digest %q", ErrInvalidMagnet, raw)
	}
	return digestHex, nil
}

// BuildTorrent constructs a valid single-file v1 .torrent payload for tests and seeding.
func BuildTorrent(name string, content []byte, trackerURL string) ([]byte, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("%w: name must not be empty", ErrInvalidTorrent)
	}

	const defaultPieceLength = 16 * 1024
	pieceLength := defaultPieceLength
	if len(content) > 16*1024*1024 {
		pieceLength = 256 * 1024
	}

	numPieces := (len(content) + pieceLength - 1) / pieceLength
	pieces := make([]byte, 0, numPieces*sha1.Size)
	for off := 0; off < len(content); off += pieceLength {
		end := min(off+pieceLength, len(content))
		sum := sha1.Sum(content[off:end])
		pieces = append(pieces, sum[:]...)
	}

	info := map[string]any{
		"length":       int64(len(content)),
		"name":         name,
		"piece length": int64(pieceLength),
		"pieces":       pieces,
	}

	root := map[string]any{
		"info": info,
	}
	if tr := strings.TrimSpace(trackerURL); tr != "" {
		root["announce"] = tr
	}

	return EncodeBencode(root)
}
