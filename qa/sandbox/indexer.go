package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type mockRelease struct {
	ID       string
	Title    string
	Media    string // "movie" or "tv"
	TMDBID   int
	TVDBID   int
	IMDbID   string // digits only without "tt", e.g. "15239678"
	Season   int
	Episode  int // 0 for season pack
	Size     int64
	Category int
	Seeders  int
	Peers    int
	PubDate  time.Time
}

// IndexerServer serves protocol-accurate Newznab and Torznab APIs plus /dl/*.nzb and /dl/*.torrent payloads.
type IndexerServer struct {
	server   *http.Server
	url      string
	releases []mockRelease
	byID     map[string]mockRelease
}

// StartIndexerServer starts the local Newznab + Torznab mock indexer on 127.0.0.1:0.
func StartIndexerServer() (*IndexerServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	releases := []mockRelease{
		// Dune: Part Two (2024, TMDB 693134, IMDb tt15239678)
		{
			ID:       "dune2-2160p-webdl",
			Title:    "Dune.Part.Two.2024.2160p.AMZN.WEB-DL.DDP5.1.Atmos.DV.HDR10Plus.H.265-FLUX",
			Media:    "movie",
			TMDBID:   693134,
			IMDbID:   "15239678",
			Size:     18_500_000_000,
			Category: 2045,
			Seeders:  142,
			Peers:    160,
			PubDate:  now.Add(-2 * time.Hour),
		},
		{
			ID:       "dune2-1080p-webdl",
			Title:    "Dune.Part.Two.2024.1080p.AMZN.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			Media:    "movie",
			TMDBID:   693134,
			IMDbID:   "15239678",
			Size:     9_200_000_000,
			Category: 2040,
			Seeders:  215,
			Peers:    240,
			PubDate:  now.Add(-4 * time.Hour),
		},
		{
			ID:       "dune2-2160p-remux",
			Title:    "Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.DV.HDR.HEVC.TrueHD.7.1.Atmos-FraMeSToR",
			Media:    "movie",
			TMDBID:   693134,
			IMDbID:   "15239678",
			Size:     64_000_000_000,
			Category: 2045,
			Seeders:  88,
			Peers:    95,
			PubDate:  now.Add(-6 * time.Hour),
		},
		// Arrival (2016, TMDB 329865, IMDb tt2543164)
		{
			ID:       "arrival-1080p-bluray",
			Title:    "Arrival.2016.1080p.BluRay.x264.DTS-HD.MA.7.1-SPARKS",
			Media:    "movie",
			TMDBID:   329865,
			IMDbID:   "2543164",
			Size:     11_400_000_000,
			Category: 2040,
			Seeders:  76,
			Peers:    82,
			PubDate:  now.Add(-8 * time.Hour),
		},
		{
			ID:       "arrival-1080p-webdl",
			Title:    "Arrival.2016.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb",
			Media:    "movie",
			TMDBID:   329865,
			IMDbID:   "2543164",
			Size:     7_600_000_000,
			Category: 2040,
			Seeders:  64,
			Peers:    70,
			PubDate:  now.Add(-10 * time.Hour),
		},
		{
			ID:       "arrival-2160p-remux",
			Title:    "Arrival.2016.2160p.UHD.BluRay.REMUX.HDR.HEVC.TrueHD.7.1-EPSiLON",
			Media:    "movie",
			TMDBID:   329865,
			IMDbID:   "2543164",
			Size:     48_000_000_000,
			Category: 2045,
			Seeders:  41,
			Peers:    45,
			PubDate:  now.Add(-12 * time.Hour),
		},
		// How to Rob a Bank (2026, TMDB 1437511, IMDb tt1437511)
		{
			ID:       "htrab-2160p-webdl",
			Title:    "How.to.Rob.a.Bank.2026.2160p.AMZN.WEB-DL.DDP5.1.Atmos.DV.HDR10Plus.H.265-FLUX",
			Media:    "movie",
			TMDBID:   1437511,
			IMDbID:   "1437511",
			Size:     14_200_000_000,
			Category: 2045,
			Seeders:  95,
			Peers:    110,
			PubDate:  now.Add(-1 * time.Hour),
		},
		{
			ID:       "htrab-1080p-webdl",
			Title:    "How.to.Rob.a.Bank.2026.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb",
			Media:    "movie",
			TMDBID:   1437511,
			IMDbID:   "1437511",
			Size:     6_800_000_000,
			Category: 2040,
			Seeders:  130,
			Peers:    145,
			PubDate:  now.Add(-3 * time.Hour),
		},
		// Severance (2022, TVDB 371980, IMDb tt11280740)
		{
			ID:       "severance-s01-pack-2160p",
			Title:    "Severance.S01.2160p.ATVP.WEB-DL.DDP5.1.H.265-GRP",
			Media:    "tv",
			TVDBID:   371980,
			IMDbID:   "11280740",
			Season:   1,
			Episode:  0,
			Size:     36_000_000_000,
			Category: 5045,
			Seeders:  180,
			Peers:    200,
			PubDate:  now.Add(-2 * time.Hour),
		},
		{
			ID:       "severance-s01e01-2160p",
			Title:    "Severance.S01E01.2160p.ATVP.WEB-DL.DDP5.1.H.265-GRP",
			Media:    "tv",
			TVDBID:   371980,
			IMDbID:   "11280740",
			Season:   1,
			Episode:  1,
			Size:     4_200_000_000,
			Category: 5045,
			Seeders:  92,
			Peers:    105,
			PubDate:  now.Add(-3 * time.Hour),
		},
		{
			ID:       "severance-s01e01-1080p",
			Title:    "Severance.S01E01.1080p.ATVP.WEB-DL.DDP5.1.H.264-NTb",
			Media:    "tv",
			TVDBID:   371980,
			IMDbID:   "11280740",
			Season:   1,
			Episode:  1,
			Size:     2_100_000_000,
			Category: 5040,
			Seeders:  110,
			Peers:    120,
			PubDate:  now.Add(-5 * time.Hour),
		},
		{
			ID:       "severance-s01e02-1080p",
			Title:    "Severance.S01E02.1080p.ATVP.WEB-DL.DDP5.1.H.264-NTb",
			Media:    "tv",
			TVDBID:   371980,
			IMDbID:   "11280740",
			Season:   1,
			Episode:  2,
			Size:     2_050_000_000,
			Category: 5040,
			Seeders:  85,
			Peers:    90,
			PubDate:  now.Add(-6 * time.Hour),
		},
		{
			ID:       "severance-s01e03-1080p",
			Title:    "Severance.S01E03.1080p.ATVP.WEB-DL.DDP5.1.H.264-NTb",
			Media:    "tv",
			TVDBID:   371980,
			IMDbID:   "11280740",
			Season:   1,
			Episode:  3,
			Size:     2_150_000_000,
			Category: 5040,
			Seeders:  78,
			Peers:    84,
			PubDate:  now.Add(-7 * time.Hour),
		},
	}

	byID := make(map[string]mockRelease, len(releases))
	for _, rel := range releases {
		byID[rel.ID] = rel
	}

	idx := &IndexerServer{
		url:      "http://" + ln.Addr().String(),
		releases: releases,
		byID:     byID,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/dl/", idx.handleDownload)
	mux.HandleFunc("/torznab/api", idx.handleTorznabAPI)
	mux.HandleFunc("/torznab", idx.handleTorznabAPI)
	mux.HandleFunc("/newznab/api", idx.handleNewznabAPI)
	mux.HandleFunc("/api", idx.handleNewznabAPI)
	mux.HandleFunc("/", idx.handleNewznabAPI)

	idx.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = idx.server.Serve(ln)
	}()

	return idx, nil
}

// URL returns the base URL of the mock indexer.
func (s *IndexerServer) URL() string {
	return s.url
}

// Close shuts down the mock indexer HTTP server.
func (s *IndexerServer) Close() error {
	return s.server.Close()
}

func (s *IndexerServer) handleNewznabAPI(w http.ResponseWriter, r *http.Request) {
	isTorznab := strings.Contains(strings.ToLower(r.URL.Path), "torznab") ||
		strings.EqualFold(r.URL.Query().Get("protocol"), "torrent")
	s.serveNab(w, r, isTorznab)
}

func (s *IndexerServer) handleTorznabAPI(w http.ResponseWriter, r *http.Request) {
	s.serveNab(w, r, true)
}

func (s *IndexerServer) serveNab(w http.ResponseWriter, r *http.Request, isTorznab bool) {
	q := r.URL.Query()
	t := strings.ToLower(strings.TrimSpace(q.Get("t")))

	switch t {
	case "caps":
		s.serveCaps(w)
	case "movie":
		s.serveFeed(w, r, "movie", isTorznab)
	case "tvsearch":
		s.serveFeed(w, r, "tv", isTorznab)
	case "search", "":
		s.serveFeed(w, r, "", isTorznab)
	default:
		s.serveFeed(w, r, "", isTorznab)
	}
}

func (s *IndexerServer) serveCaps(w http.ResponseWriter) {
	const capsXML = `<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server version="1.0" title="Telecine QA Indexer" />
  <limits max="100" default="100" />
  <searching>
    <search available="yes" supportedParams="q" />
    <tv-search available="yes" supportedParams="q,tvdbid,imdbid,season,ep" />
    <movie-search available="yes" supportedParams="q,imdbid,tmdbid" />
  </searching>
  <categories>
    <category id="2000" name="Movies">
      <subcat id="2030" name="Movies/SD" />
      <subcat id="2040" name="Movies/HD" />
      <subcat id="2045" name="Movies/UHD" />
    </category>
    <category id="5000" name="TV">
      <subcat id="5030" name="TV/SD" />
      <subcat id="5040" name="TV/HD" />
      <subcat id="5045" name="TV/UHD" />
    </category>
  </categories>
</caps>`
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(capsXML))
}

func (s *IndexerServer) serveFeed(w http.ResponseWriter, r *http.Request, mediaFilter string, isTorznab bool) {
	q := r.URL.Query()
	tmdbFilter, _ := strconv.Atoi(strings.TrimSpace(q.Get("tmdbid")))
	tvdbFilter, _ := strconv.Atoi(strings.TrimSpace(q.Get("tvdbid")))
	imdbFilter := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(q.Get("imdbid"))), "tt")
	seasonFilter, hasSeason := parseOptionalInt(q.Get("season"))
	epFilter, hasEp := parseOptionalInt(q.Get("ep"))
	queryText := strings.ToLower(strings.TrimSpace(q.Get("q")))

	var matched []mockRelease
	for _, rel := range s.releases {
		if mediaFilter != "" && rel.Media != mediaFilter {
			continue
		}
		if tmdbFilter > 0 && rel.TMDBID != tmdbFilter {
			continue
		}
		if tvdbFilter > 0 && rel.TVDBID != tvdbFilter {
			continue
		}
		if imdbFilter != "" && strings.TrimLeft(rel.IMDbID, "0") != strings.TrimLeft(imdbFilter, "0") {
			continue
		}
		if hasSeason && rel.Season != seasonFilter {
			continue
		}
		if hasEp && rel.Episode != epFilter {
			continue
		}
		if queryText != "" {
			normalizedTitle := strings.ToLower(strings.ReplaceAll(rel.Title, ".", " "))
			tokens := strings.Fields(queryText)
			allHit := true
			for _, tok := range tokens {
				if !strings.Contains(normalizedTitle, tok) {
					allHit = false
					break
				}
			}
			if !allHit {
				continue
			}
		}
		matched = append(matched, rel)
	}

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString(`<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/" xmlns:torznab="http://torznab.com/schemas/2015/feed">` + "\n")
	buf.WriteString("  <channel>\n")
	buf.WriteString("    <title>Telecine QA Indexer</title>\n")

	for _, rel := range matched {
		ext := ".nzb"
		mimeType := "application/x-nzb"
		attrNS := "newznab"
		guidPrefix := "nzb"
		if isTorznab {
			ext = ".torrent"
			mimeType = "application/x-bittorrent"
			attrNS = "torznab"
			guidPrefix = "tor"
		}
		dlURL := fmt.Sprintf("%s/dl/%s%s", s.url, rel.ID, ext)
		guid := fmt.Sprintf("%s/details/%s-%s", s.url, guidPrefix, rel.ID)

		buf.WriteString("    <item>\n")
		fmt.Fprintf(&buf, "      <title>%s</title>\n", xmlEscape(rel.Title))
		fmt.Fprintf(&buf, "      <guid isPermaLink=\"true\">%s</guid>\n", xmlEscape(guid))
		fmt.Fprintf(&buf, "      <link>%s</link>\n", xmlEscape(dlURL))
		fmt.Fprintf(&buf, "      <pubDate>%s</pubDate>\n", rel.PubDate.Format(time.RFC1123Z))
		fmt.Fprintf(&buf, "      <size>%d</size>\n", rel.Size)
		fmt.Fprintf(&buf, "      <enclosure url=\"%s\" length=\"%d\" type=\"%s\" />\n", xmlEscape(dlURL), rel.Size, mimeType)
		fmt.Fprintf(&buf, "      <%s:attr name=\"category\" value=\"%d\" />\n", attrNS, rel.Category)
		fmt.Fprintf(&buf, "      <%s:attr name=\"size\" value=\"%d\" />\n", attrNS, rel.Size)
		if rel.TMDBID > 0 {
			fmt.Fprintf(&buf, "      <%s:attr name=\"tmdbid\" value=\"%d\" />\n", attrNS, rel.TMDBID)
		}
		if rel.TVDBID > 0 {
			fmt.Fprintf(&buf, "      <%s:attr name=\"tvdbid\" value=\"%d\" />\n", attrNS, rel.TVDBID)
		}
		if rel.IMDbID != "" {
			fmt.Fprintf(&buf, "      <%s:attr name=\"imdbid\" value=\"%s\" />\n", attrNS, xmlEscape(rel.IMDbID))
		}
		if rel.Season > 0 {
			fmt.Fprintf(&buf, "      <%s:attr name=\"season\" value=\"%d\" />\n", attrNS, rel.Season)
		}
		if rel.Episode > 0 {
			fmt.Fprintf(&buf, "      <%s:attr name=\"episode\" value=\"%d\" />\n", attrNS, rel.Episode)
		}
		if isTorznab {
			_, infoHash := buildMinimalTorrent(rel.Title, rel.Size)
			fmt.Fprintf(&buf, "      <torznab:attr name=\"seeders\" value=\"%d\" />\n", rel.Seeders)
			fmt.Fprintf(&buf, "      <torznab:attr name=\"peers\" value=\"%d\" />\n", rel.Peers)
			fmt.Fprintf(&buf, "      <torznab:attr name=\"infohash\" value=\"%s\" />\n", infoHash)
			fmt.Fprintf(&buf, "      <torznab:attr name=\"downloadvolumefactor\" value=\"0\" />\n")
			fmt.Fprintf(&buf, "      <torznab:attr name=\"uploadvolumefactor\" value=\"1\" />\n")
		}
		buf.WriteString("    </item>\n")
	}

	buf.WriteString("  </channel>\n</rss>\n")

	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *IndexerServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	relPart := strings.TrimPrefix(r.URL.Path, "/dl/")
	switch {
	case strings.HasSuffix(relPart, ".nzb"):
		id := strings.TrimSuffix(relPart, ".nzb")
		title := id
		if rel, ok := s.byID[id]; ok {
			title = rel.Title
		}
		payload := buildMinimalNZB(title)
		w.Header().Set("Content-Type", "application/x-nzb")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.nzb"`, sanitizePathComponent(title)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)

	case strings.HasSuffix(relPart, ".torrent"):
		id := strings.TrimSuffix(relPart, ".torrent")
		title := id
		var size int64 = 1024 * 1024 * 1024
		if rel, ok := s.byID[id]; ok {
			title = rel.Title
			size = rel.Size
		}
		payload, _ := buildMinimalTorrent(title, size)
		w.Header().Set("Content-Type", "application/x-bittorrent")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.torrent"`, sanitizePathComponent(title)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)

	default:
		http.NotFound(w, r)
	}
}

func buildMinimalNZB(title string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString(`<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` + "\n")
	buf.WriteString("  <head>\n")
	fmt.Fprintf(&buf, "    <meta type=\"title\">%s</meta>\n", xmlEscape(title))
	buf.WriteString("  </head>\n")
	fmt.Fprintf(&buf, "  <file poster=\"qa@telecine.local\" date=\"%d\" subject=\"%s.mkv (1/1)\">\n", time.Now().Unix(), xmlEscape(title))
	buf.WriteString("    <groups><group>alt.binaries.movies</group></groups>\n")
	buf.WriteString("    <segments>\n")
	fmt.Fprintf(&buf, "      <segment bytes=\"1048576\" number=\"1\">%s-seg1@qa.telecine.local</segment>\n", xmlEscape(sanitizePathComponent(title)))
	buf.WriteString("    </segments>\n")
	buf.WriteString("  </file>\n")
	buf.WriteString("</nzb>\n")
	return buf.Bytes()
}

// buildMinimalTorrent constructs a valid bencoded v1 .torrent file (keys sorted per BEP 3)
// and returns the raw bytes along with its lowercase hex SHA-1 infohash.
func buildMinimalTorrent(name string, totalSize int64) ([]byte, string) {
	if totalSize <= 0 {
		totalSize = 1048576
	}
	pieceHash := sha1.Sum([]byte("telecine-qa-piece:" + name))

	var info bytes.Buffer
	info.WriteByte('d')
	writeBencodeString(&info, "length")
	fmt.Fprintf(&info, "i%de", totalSize)
	writeBencodeString(&info, "name")
	writeBencodeString(&info, name)
	writeBencodeString(&info, "piece length")
	fmt.Fprintf(&info, "i%de", 262144)
	writeBencodeString(&info, "pieces")
	fmt.Fprintf(&info, "%d:", len(pieceHash))
	info.Write(pieceHash[:])
	info.WriteByte('e')

	infoBytes := info.Bytes()
	sum := sha1.Sum(infoBytes)
	infoHash := hex.EncodeToString(sum[:])

	var root bytes.Buffer
	root.WriteByte('d')
	writeBencodeString(&root, "announce")
	writeBencodeString(&root, "http://127.0.0.1/announce")
	writeBencodeString(&root, "created by")
	writeBencodeString(&root, "telecine-qa-sandbox")
	writeBencodeString(&root, "info")
	root.Write(infoBytes)
	root.WriteByte('e')

	return root.Bytes(), infoHash
}

func writeBencodeString(buf *bytes.Buffer, s string) {
	fmt.Fprintf(buf, "%d:%s", len(s), s)
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func parseOptionalInt(raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, false
	}
	return n, true
}
