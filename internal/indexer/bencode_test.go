package indexer_test

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/indexer"
)

func TestBencodeRoundTrip(t *testing.T) {
	input := map[string]any{
		"z": int64(-42),
		"a": []any{"hello", int64(0), []byte{0x00, 0xff, 0x10}},
		"m": map[string]any{
			"b": "two",
			"a": int64(1),
		},
	}

	encoded, err := indexer.EncodeBencode(input)
	if err != nil {
		t.Fatalf("EncodeBencode failed: %v", err)
	}

	// Verify canonical sorted dictionary key order: a, m (a, b), z.
	wantPrefix := "d1:al5:hello"
	if !strings.HasPrefix(string(encoded), wantPrefix) {
		t.Fatalf("expected canonical sorted bencode starting with %q, got %q", wantPrefix, string(encoded))
	}

	decoded, err := indexer.DecodeBencode(encoded)
	if err != nil {
		t.Fatalf("DecodeBencode failed: %v", err)
	}

	root, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T", decoded)
	}
	if got := root["z"]; got != int64(-42) {
		t.Fatalf("expected z=-42, got %#v", got)
	}
	m, ok := root["m"].(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any for m, got %T", root["m"])
	}
	mb, ok := m["b"].([]byte)
	if !ok || m["a"] != int64(1) || string(mb) != "two" {
		t.Fatalf("unexpected nested dict: %#v", root["m"])
	}
	list, ok := root["a"].([]any)
	if !ok || len(list) != 3 {
		t.Fatalf("unexpected list: %#v", root["a"])
	}
	rawItem, ok := list[2].([]byte)
	if !ok || !bytes.Equal(rawItem, []byte{0x00, 0xff, 0x10}) {
		t.Fatalf("binary byte string corrupted: %#v", list[2])
	}
}

func TestBencodeRejectsMalformed(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"trailing bytes", "i42eextra"},
		{"negative zero", "i-0e"},
		{"leading zero int", "i01e"},
		{"leading zero negative int", "i-01e"},
		{"empty int", "ie"},
		{"unterminated int", "i123"},
		{"leading zero string len", "01:a"},
		{"truncated string", "5:abc"},
		{"unterminated list", "li1e"},
		{"unterminated dict", "d1:ai1e"},
		{"unsorted dict keys", "d1:bi1e1:ai2ee"},
		{"duplicate dict keys", "d1:ai1e1:ai2ee"},
		{"non-string dict key", "di1ei2ee"},
		{"deep nesting", strings.Repeat("l", 140) + strings.Repeat("e", 140)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := indexer.DecodeBencode([]byte(tc.input))
			if err == nil {
				t.Fatalf("expected error for %s (%q), got nil", tc.name, tc.input)
			}
			if !errors.Is(err, indexer.ErrInvalidBencode) {
				t.Fatalf("expected ErrInvalidBencode for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestParseTorrentV1SingleFileAndBuildTorrent(t *testing.T) {
	content := bytes.Repeat([]byte("telecine-movie-payload-"), 1500)
	raw, err := indexer.BuildTorrent("Inception.2010.1080p.mkv", content, "https://tracker.example.com/announce")
	if err != nil {
		t.Fatalf("BuildTorrent failed: %v", err)
	}

	meta, err := indexer.ParseTorrent(raw)
	if err != nil {
		t.Fatalf("ParseTorrent failed: %v", err)
	}

	if meta.Name != "Inception.2010.1080p.mkv" {
		t.Fatalf("unexpected name %q", meta.Name)
	}
	if meta.TotalSize != int64(len(content)) {
		t.Fatalf("expected totalSize=%d, got %d", len(content), meta.TotalSize)
	}
	if len(meta.Files) != 1 || meta.Files[0].Path != "Inception.2010.1080p.mkv" || meta.Files[0].Length != int64(len(content)) {
		t.Fatalf("unexpected files: %#v", meta.Files)
	}
	if len(meta.InfoHashV1) != 40 || meta.InfoHash != meta.InfoHashV1 {
		t.Fatalf("unexpected v1 infohash: infoHash=%q v1=%q", meta.InfoHash, meta.InfoHashV1)
	}
	if meta.InfoHashV2 != "" {
		t.Fatalf("did not expect v2 infohash on v1 torrent, got %q", meta.InfoHashV2)
	}
	if len(meta.Trackers) != 1 || meta.Trackers[0] != "https://tracker.example.com/announce" {
		t.Fatalf("unexpected trackers: %#v", meta.Trackers)
	}
}

func TestParseTorrentV1MultiFilePreservesRawInfoBytes(t *testing.T) {
	infoRaw, err := indexer.EncodeBencode(map[string]any{
		"files": []any{
			map[string]any{
				"length": int64(1024),
				"path":   []string{"Inception (2010)", "Inception.2010.mkv"},
			},
			map[string]any{
				"length": int64(512),
				"path":   []string{"Inception (2010)", "Subs", "English.srt"},
			},
		},
		"name":         "Inception (2010)",
		"piece length": int64(16384),
		"pieces":       bytes.Repeat([]byte{0xab}, 20),
		"private":      int64(1),
		"x-custom":     "preserved-in-hash",
	})
	if err != nil {
		t.Fatalf("EncodeBencode info failed: %v", err)
	}

	wantSum := sha1.Sum(infoRaw)
	wantHash := hex.EncodeToString(wantSum[:])

	created := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC)
	torrentBytes, err := indexer.EncodeBencode(map[string]any{
		"announce": "https://t1.example.com/ann",
		"announce-list": []any{
			[]string{"https://t1.example.com/ann", "https://t2.example.com/ann"},
			[]string{"udp://t3.example.com:6969"},
		},
		"comment":       "Test release",
		"created by":    "telecine-test",
		"creation date": created.Unix(),
		"info":          indexer.BencodeRaw(infoRaw),
	})
	if err != nil {
		t.Fatalf("EncodeBencode torrent failed: %v", err)
	}

	meta, err := indexer.ParseTorrent(torrentBytes)
	if err != nil {
		t.Fatalf("ParseTorrent failed: %v", err)
	}

	if meta.InfoHashV1 != wantHash || meta.InfoHash != wantHash {
		t.Fatalf("infohash mismatch: got %q/%q want %q", meta.InfoHash, meta.InfoHashV1, wantHash)
	}
	if !meta.Private {
		t.Fatalf("expected private=true")
	}
	if meta.TotalSize != 1536 {
		t.Fatalf("expected totalSize=1536, got %d", meta.TotalSize)
	}
	if len(meta.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(meta.Files))
	}
	if meta.Files[1].Path != "Inception (2010)/Subs/English.srt" || meta.Files[1].Length != 512 {
		t.Fatalf("unexpected second file: %#v", meta.Files[1])
	}
	if !meta.CreationDate.Equal(created) || meta.Comment != "Test release" || meta.CreatedBy != "telecine-test" {
		t.Fatalf("unexpected metadata: date=%v comment=%q createdBy=%q", meta.CreationDate, meta.Comment, meta.CreatedBy)
	}
	wantTrackers := []string{"https://t1.example.com/ann", "https://t2.example.com/ann", "udp://t3.example.com:6969"}
	if len(meta.Trackers) != len(wantTrackers) {
		t.Fatalf("expected %d trackers, got %#v", len(wantTrackers), meta.Trackers)
	}
	for i, tr := range wantTrackers {
		if meta.Trackers[i] != tr {
			t.Fatalf("tracker[%d]=%q, want %q", i, meta.Trackers[i], tr)
		}
	}
}

func TestParseTorrentV2AndHybrid(t *testing.T) {
	piecesRoot := bytes.Repeat([]byte{0x11}, 32)
	v2InfoRaw, err := indexer.EncodeBencode(map[string]any{
		"file tree": map[string]any{
			"Movie.2025": map[string]any{
				"Movie.2025.mkv": map[string]any{
					"": map[string]any{
						"length":      int64(4096),
						"pieces root": piecesRoot,
					},
				},
				"Subs": map[string]any{
					"eng.srt": map[string]any{
						"": map[string]any{
							"length": int64(0),
						},
					},
				},
			},
		},
		"meta version": int64(2),
		"name":         "Movie.2025",
		"piece length": int64(16384),
	})
	if err != nil {
		t.Fatalf("encode v2 info failed: %v", err)
	}

	v2Bytes, err := indexer.EncodeBencode(map[string]any{
		"info": indexer.BencodeRaw(v2InfoRaw),
	})
	if err != nil {
		t.Fatalf("encode v2 torrent failed: %v", err)
	}

	v2Meta, err := indexer.ParseTorrent(v2Bytes)
	if err != nil {
		t.Fatalf("ParseTorrent v2 failed: %v", err)
	}

	wantV2Sum := sha256.Sum256(v2InfoRaw)
	wantV2Hex := hex.EncodeToString(wantV2Sum[:])
	if v2Meta.InfoHashV1 != "" {
		t.Fatalf("expected empty v1 hash for v2-only torrent, got %q", v2Meta.InfoHashV1)
	}
	if v2Meta.InfoHashV2 != wantV2Hex || v2Meta.InfoHash != wantV2Hex {
		t.Fatalf("v2 hash mismatch: got %q/%q want %q", v2Meta.InfoHash, v2Meta.InfoHashV2, wantV2Hex)
	}
	if v2Meta.InfoHashV2Trunc != wantV2Hex[:40] {
		t.Fatalf("v2 truncated hash mismatch: got %q want %q", v2Meta.InfoHashV2Trunc, wantV2Hex[:40])
	}
	if v2Meta.TotalSize != 4096 || len(v2Meta.Files) != 2 {
		t.Fatalf("unexpected v2 files/size: total=%d files=%#v", v2Meta.TotalSize, v2Meta.Files)
	}

	// Hybrid v1+v2 torrent
	hybridInfoRaw, err := indexer.EncodeBencode(map[string]any{
		"file tree": map[string]any{
			"Hybrid.2025.mkv": map[string]any{
				"": map[string]any{
					"length":      int64(8192),
					"pieces root": piecesRoot,
				},
			},
		},
		"length":       int64(8192),
		"meta version": int64(2),
		"name":         "Hybrid.2025.mkv",
		"piece length": int64(16384),
		"pieces":       bytes.Repeat([]byte{0xcd}, 20),
	})
	if err != nil {
		t.Fatalf("encode hybrid info failed: %v", err)
	}
	hybridBytes, err := indexer.EncodeBencode(map[string]any{
		"info": indexer.BencodeRaw(hybridInfoRaw),
	})
	if err != nil {
		t.Fatalf("encode hybrid torrent failed: %v", err)
	}

	hybridMeta, err := indexer.ParseTorrent(hybridBytes)
	if err != nil {
		t.Fatalf("ParseTorrent hybrid failed: %v", err)
	}
	wantHybridV1 := sha1.Sum(hybridInfoRaw)
	wantHybridV2 := sha256.Sum256(hybridInfoRaw)
	if hybridMeta.InfoHashV1 != hex.EncodeToString(wantHybridV1[:]) {
		t.Fatalf("hybrid v1 hash mismatch: got %q", hybridMeta.InfoHashV1)
	}
	if hybridMeta.InfoHashV2 != hex.EncodeToString(wantHybridV2[:]) {
		t.Fatalf("hybrid v2 hash mismatch: got %q", hybridMeta.InfoHashV2)
	}
	if hybridMeta.InfoHash != hybridMeta.InfoHashV1 {
		t.Fatalf("expected primary InfoHash to prefer v1 on hybrid torrent")
	}
	if hybridMeta.InfoHashV2Trunc != hybridMeta.InfoHashV2[:40] {
		t.Fatalf("hybrid v2 truncated hash mismatch")
	}
}

func TestParseTorrentRejectsInvalid(t *testing.T) {
	noInfo, _ := indexer.EncodeBencode(map[string]any{"announce": "http://x"})
	badPieces, _ := indexer.EncodeBencode(map[string]any{
		"info": map[string]any{
			"length":       int64(10),
			"name":         "x.mkv",
			"piece length": int64(16384),
			"pieces":       []byte("too-short"),
		},
	})
	traversal, _ := indexer.EncodeBencode(map[string]any{
		"info": map[string]any{
			"files": []any{
				map[string]any{
					"length": int64(10),
					"path":   []string{"..", "evil.mkv"},
				},
			},
			"name":         "bad",
			"piece length": int64(16384),
			"pieces":       bytes.Repeat([]byte{1}, 20),
		},
	})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"malformed bencode", []byte("not-bencode")},
		{"missing info", noInfo},
		{"bad pieces", badPieces},
		{"path traversal", traversal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := indexer.ParseTorrent(tc.data); !errors.Is(err, indexer.ErrInvalidTorrent) {
				t.Fatalf("expected ErrInvalidTorrent for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestParseMagnet(t *testing.T) {
	rawHashBytes := bytes.Repeat([]byte{0xab}, 20)
	hexHash := hex.EncodeToString(rawHashBytes)
	b32Hash := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rawHashBytes)
	v2Hash := strings.Repeat("ef", 32)

	t.Run("hex btih with trackers and display name", func(t *testing.T) {
		uri := "magnet:?xt=urn:btih:" + strings.ToUpper(hexHash) +
			"&dn=Dune+Part+Two+%282024%29&tr=udp%3A%2F%2Ftracker1.example%3A80&tr=https%3A%2F%2Ftracker2.example%2Fann&tr=udp%3A%2F%2Ftracker1.example%3A80&xl=4294967296"
		m, err := indexer.ParseMagnet(uri)
		if err != nil {
			t.Fatalf("ParseMagnet failed: %v", err)
		}
		if m.InfoHash != hexHash || m.InfoHashV1 != hexHash {
			t.Fatalf("expected normalized lowercase hex %q, got %q/%q", hexHash, m.InfoHash, m.InfoHashV1)
		}
		if m.DisplayName != "Dune Part Two (2024)" {
			t.Fatalf("unexpected displayName %q", m.DisplayName)
		}
		if m.ExactLength != 4294967296 {
			t.Fatalf("unexpected exactLength %d", m.ExactLength)
		}
		if len(m.Trackers) != 2 {
			t.Fatalf("expected deduplicated 2 trackers, got %#v", m.Trackers)
		}
	})

	t.Run("base32 btih", func(t *testing.T) {
		uri := "magnet:?xt=urn:btih:" + strings.ToLower(b32Hash) + "&dn=Sample"
		m, err := indexer.ParseMagnet(uri)
		if err != nil {
			t.Fatalf("ParseMagnet base32 failed: %v", err)
		}
		if m.InfoHashV1 != hexHash || m.InfoHash != hexHash {
			t.Fatalf("base32 decode mismatch: got %q, want %q", m.InfoHashV1, hexHash)
		}
	})

	t.Run("v2 btmh", func(t *testing.T) {
		uri := "magnet:?xt=urn:btmh:1220" + strings.ToUpper(v2Hash)
		m, err := indexer.ParseMagnet(uri)
		if err != nil {
			t.Fatalf("ParseMagnet btmh failed: %v", err)
		}
		if m.InfoHashV2 != v2Hash || m.InfoHash != v2Hash || m.InfoHashV2Trunc != v2Hash[:40] {
			t.Fatalf("unexpected v2 magnet hashes: %#v", m)
		}
	})

	t.Run("hybrid btih and btmh", func(t *testing.T) {
		uri := "magnet:?xt=urn:btih:" + hexHash + "&xt=urn:btmh:1220" + v2Hash
		m, err := indexer.ParseMagnet(uri)
		if err != nil {
			t.Fatalf("ParseMagnet hybrid failed: %v", err)
		}
		if m.InfoHash != hexHash || m.InfoHashV1 != hexHash || m.InfoHashV2 != v2Hash || m.InfoHashV2Trunc != v2Hash[:40] {
			t.Fatalf("unexpected hybrid magnet hashes: %#v", m)
		}
	})

	t.Run("invalid magnets", func(t *testing.T) {
		bad := []string{
			"",
			"https://example.com/file.torrent",
			"magnet:?dn=NoHash",
			"magnet:?xt=urn:btih:tooshort",
			"magnet:?xt=urn:btmh:9999" + v2Hash,
			"magnet:?xt=urn:btih:" + hexHash + "&xl=-5",
		}
		for _, uri := range bad {
			if _, err := indexer.ParseMagnet(uri); !errors.Is(err, indexer.ErrInvalidMagnet) {
				t.Fatalf("expected ErrInvalidMagnet for %q, got %v", uri, err)
			}
		}
	})
}

func TestParseTorrentV1SingleFile_RejectsUnsafeInfoName(t *testing.T) {
	badNames := []string{
		"../evil",
		"a/b",
		`a\b`,
		"..",
		".",
	}

	for _, badName := range badNames {
		t.Run(badName, func(t *testing.T) {
			infoRaw, err := indexer.EncodeBencode(map[string]any{
				"length":       int64(1024),
				"name":         badName,
				"piece length": int64(16384),
				"pieces":       bytes.Repeat([]byte{0x01}, 20),
			})
			if err != nil {
				t.Fatalf("encode info: %v", err)
			}
			torrentBytes, err := indexer.EncodeBencode(map[string]any{
				"info": indexer.BencodeRaw(infoRaw),
			})
			if err != nil {
				t.Fatalf("encode torrent: %v", err)
			}

			if _, err := indexer.ParseTorrent(torrentBytes); !errors.Is(err, indexer.ErrInvalidTorrent) {
				t.Fatalf("expected ErrInvalidTorrent for info.name=%q, got %v", badName, err)
			}
		})
	}

	t.Run("valid name.utf-8 with invalid fallback name is rejected", func(t *testing.T) {
		infoRaw, err := indexer.EncodeBencode(map[string]any{
			"length":       int64(1024),
			"name":         "../evil.mkv",
			"name.utf-8":   "safe-movie.mkv",
			"piece length": int64(16384),
			"pieces":       bytes.Repeat([]byte{0x01}, 20),
		})
		if err != nil {
			t.Fatalf("encode info: %v", err)
		}
		torrentBytes, err := indexer.EncodeBencode(map[string]any{
			"info": indexer.BencodeRaw(infoRaw),
		})
		if err != nil {
			t.Fatalf("encode torrent: %v", err)
		}
		if _, err := indexer.ParseTorrent(torrentBytes); !errors.Is(err, indexer.ErrInvalidTorrent) {
			t.Fatalf("expected ErrInvalidTorrent when fallback name is invalid, got %v", err)
		}
	})

	t.Run("valid name.utf-8 and valid fallback name returns preferred name.utf-8", func(t *testing.T) {
		infoRaw, err := indexer.EncodeBencode(map[string]any{
			"length":       int64(1024),
			"name":         "fallback.mkv",
			"name.utf-8":   "preferred-utf8.mkv",
			"piece length": int64(16384),
			"pieces":       bytes.Repeat([]byte{0x01}, 20),
		})
		if err != nil {
			t.Fatalf("encode info: %v", err)
		}
		torrentBytes, err := indexer.EncodeBencode(map[string]any{
			"info": indexer.BencodeRaw(infoRaw),
		})
		if err != nil {
			t.Fatalf("encode torrent: %v", err)
		}
		meta, err := indexer.ParseTorrent(torrentBytes)
		if err != nil {
			t.Fatalf("ParseTorrent failed: %v", err)
		}
		if meta.Name != "preferred-utf8.mkv" {
			t.Fatalf("meta.Name = %q, want %q", meta.Name, "preferred-utf8.mkv")
		}
	})

	t.Run("valid path.utf-8 with invalid fallback path is rejected", func(t *testing.T) {
		infoRaw, err := indexer.EncodeBencode(map[string]any{
			"name":         "bundle",
			"piece length": int64(16384),
			"pieces":       bytes.Repeat([]byte{0x01}, 20),
			"files": []any{
				map[string]any{
					"length":     int64(1024),
					"path":       []string{"..", "evil.mkv"},
					"path.utf-8": []string{"safe", "movie.mkv"},
				},
			},
		})
		if err != nil {
			t.Fatalf("encode info: %v", err)
		}
		torrentBytes, err := indexer.EncodeBencode(map[string]any{
			"info": indexer.BencodeRaw(infoRaw),
		})
		if err != nil {
			t.Fatalf("encode torrent: %v", err)
		}
		if _, err := indexer.ParseTorrent(torrentBytes); !errors.Is(err, indexer.ErrInvalidTorrent) {
			t.Fatalf("expected ErrInvalidTorrent when fallback path is invalid, got %v", err)
		}
	})
}

func TestParseTorrentHybrid_ValidatesV1FilesAlongsideV2Tree(t *testing.T) {
	piecesRoot := bytes.Repeat([]byte{0x22}, 32)
	validV2Tree := map[string]any{
		"Movie.2025": map[string]any{
			"Movie.2025.mkv": map[string]any{
				"": map[string]any{
					"length":      int64(4096),
					"pieces root": piecesRoot,
				},
			},
		},
	}

	t.Run("rejects hybrid torrent with invalid v1 path alongside valid v2 tree", func(t *testing.T) {
		infoRaw, err := indexer.EncodeBencode(map[string]any{
			"file tree": validV2Tree,
			"files": []any{
				map[string]any{
					"length": int64(4096),
					"path":   []string{"..", "evil.mkv"},
				},
			},
			"meta version": int64(2),
			"name":         "Movie.2025",
			"piece length": int64(16384),
			"pieces":       bytes.Repeat([]byte{0xab}, 20),
		})
		if err != nil {
			t.Fatalf("encode hybrid info: %v", err)
		}
		torrentBytes, err := indexer.EncodeBencode(map[string]any{
			"info": indexer.BencodeRaw(infoRaw),
		})
		if err != nil {
			t.Fatalf("encode hybrid torrent: %v", err)
		}

		if _, err := indexer.ParseTorrent(torrentBytes); !errors.Is(err, indexer.ErrInvalidTorrent) {
			t.Fatalf("expected ErrInvalidTorrent for hybrid torrent with invalid v1 path, got %v", err)
		}
	})

	t.Run("rejects hybrid torrent with invalid v1 fallback path alongside valid path.utf-8 and v2 tree", func(t *testing.T) {
		infoRaw, err := indexer.EncodeBencode(map[string]any{
			"file tree": validV2Tree,
			"files": []any{
				map[string]any{
					"length":     int64(4096),
					"path":       []string{"..", "evil.mkv"},
					"path.utf-8": []string{"Movie.2025.mkv"},
				},
			},
			"meta version": int64(2),
			"name":         "Movie.2025",
			"piece length": int64(16384),
			"pieces":       bytes.Repeat([]byte{0xab}, 20),
		})
		if err != nil {
			t.Fatalf("encode hybrid info: %v", err)
		}
		torrentBytes, err := indexer.EncodeBencode(map[string]any{
			"info": indexer.BencodeRaw(infoRaw),
		})
		if err != nil {
			t.Fatalf("encode hybrid torrent: %v", err)
		}

		if _, err := indexer.ParseTorrent(torrentBytes); !errors.Is(err, indexer.ErrInvalidTorrent) {
			t.Fatalf("expected ErrInvalidTorrent for hybrid torrent with invalid v1 fallback path, got %v", err)
		}
	})

	t.Run("accepts valid multi-file hybrid torrent and reports v2 tree files and total", func(t *testing.T) {
		infoRaw, err := indexer.EncodeBencode(map[string]any{
			"file tree": validV2Tree,
			"files": []any{
				map[string]any{
					"length": int64(4096),
					"path":   []string{"Movie.2025.mkv"},
				},
				map[string]any{
					"attr":   "p",
					"length": int64(12288),
					"path":   []string{".pad", "12288"},
				},
			},
			"meta version": int64(2),
			"name":         "Movie.2025",
			"piece length": int64(16384),
			"pieces":       bytes.Repeat([]byte{0xab}, 20),
		})
		if err != nil {
			t.Fatalf("encode hybrid info: %v", err)
		}
		torrentBytes, err := indexer.EncodeBencode(map[string]any{
			"info": indexer.BencodeRaw(infoRaw),
		})
		if err != nil {
			t.Fatalf("encode hybrid torrent: %v", err)
		}

		meta, err := indexer.ParseTorrent(torrentBytes)
		if err != nil {
			t.Fatalf("ParseTorrent valid hybrid failed: %v", err)
		}
		if meta.TotalSize != 4096 {
			t.Fatalf("expected v2 TotalSize=4096, got %d", meta.TotalSize)
		}
		if len(meta.Files) != 1 || meta.Files[0].Path != "Movie.2025/Movie.2025.mkv" || meta.Files[0].Length != 4096 {
			t.Fatalf("expected v2 file tree entry, got %#v", meta.Files)
		}
	})
}
