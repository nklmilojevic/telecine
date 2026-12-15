package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

// submittedGrab is a release a download client accepted: the client, the
// category it went under, and the IDs the download is known by.
type submittedGrab struct {
	cfg        domain.DownloadClientConfig
	category   string
	downloadID string
	infoHash   string
}

// grabNoun names a media type's grabs in error messages: "" or "TV ".
func grabNoun(mediaType domain.MediaType) string {
	if mediaType == domain.MediaTypeSeries {
		return "TV "
	}
	return ""
}

// submitGrab fetches a release from its indexer and hands it to the
// download client for the movie's or series' tags, under the media type's
// category. An unknown release.Protocol is filled from the payload. A TV
// grab is also counted in the indexer's grab stats.
func (s *Service) submitGrab(ctx context.Context, mediaType domain.MediaType, tags []int64, release *domain.ReleaseInfo) (submittedGrab, error) {
	fetchURL := strings.TrimSpace(release.DownloadURL)
	if fetchURL == "" {
		fetchURL = strings.TrimSpace(release.MagnetURL)
	}
	if fetchURL == "" {
		return submittedGrab{}, fmt.Errorf("release %q has no downloadUrl or magnetUrl", release.Title)
	}

	_, idxMap, err := s.loadIndexers(ctx)
	if err != nil {
		return submittedGrab{}, err
	}

	var payload *indexer.DownloadedPayload
	if idxCfg, ok := idxMap[release.IndexerID]; ok {
		proxies, perr := s.loadIndexerProxies(ctx)
		if perr != nil {
			return submittedGrab{}, perr
		}
		idxClient, cerr := s.buildIndexerClient(idxCfg, proxies)
		if cerr != nil {
			return submittedGrab{}, cerr
		}
		stats := mediaType == domain.MediaTypeSeries
		var start time.Time
		if stats {
			start = s.nowFn().UTC()
		}
		payload, err = idxClient.FetchDownload(ctx, fetchURL)
		var elapsed time.Duration
		if stats {
			elapsed = s.nowFn().UTC().Sub(start)
		}
		if err != nil {
			s.recordIndexerFailure(idxCfg.ID, err)
			if stats {
				s.recordIndexerGrab(ctx, idxCfg.ID, release.Title, false, elapsed, err.Error())
			}
			return submittedGrab{}, fmt.Errorf("fetch release %q from indexer %q: %w", release.Title, idxCfg.Name, err)
		}
		s.backoff.RecordSuccess(idxCfg.ID)
		if stats {
			s.recordIndexerGrab(ctx, idxCfg.ID, release.Title, true, elapsed, "")
		}
	} else {
		// Fallback for synthetic/pushed releases without an indexer ID in DB.
		payload = &indexer.DownloadedPayload{
			Protocol:  release.Protocol,
			MagnetURL: release.MagnetURL,
		}
	}

	if release.Protocol == "" || release.Protocol == domain.ProtocolUnknown {
		release.Protocol = payload.Protocol
	}

	client, entry, err := s.selectDownloadClientEntry(ctx, release.Protocol, tags)
	if err != nil {
		return submittedGrab{}, err
	}
	// The media type's own category, unless the client has none or would
	// use the other media type's.
	own, other := entry.movieCategory, entry.tvCategory
	if mediaType == domain.MediaTypeSeries {
		own, other = other, own
	}
	category := strings.TrimSpace(download.CategoryForMedia(client, mediaType))
	if own != "" && (category == "" || (other != "" && strings.EqualFold(category, other) && !strings.EqualFold(own, other))) {
		category = own
	}

	infoHash := extractReleaseInfoHash(*release, payload)
	filename := strings.TrimSpace(payload.Filename)
	if filename == "" {
		ext := ".torrent"
		if release.Protocol == domain.ProtocolUsenet {
			ext = ".nzb"
		}
		filename = organizer.CleanFileNameWithConfig(release.Title, organizer.DefaultNamingConfig()) + ext
	}

	addURL := fetchURL
	if payload.MagnetURL != "" {
		addURL = payload.MagnetURL
	}

	downloadID, err := client.Add(ctx, download.AddRequest{
		Title:       release.Title,
		DownloadURL: addURL,
		Filename:    filename,
		Data:        payload.Data,
		Category:    category,
		MediaType:   mediaType,
		InfoHash:    infoHash,
	})
	if err != nil {
		return submittedGrab{}, fmt.Errorf("submit %srelease %q to download client %q: %w", grabNoun(mediaType), release.Title, entry.cfg.Name, err)
	}

	downloadID = strings.TrimSpace(downloadID)
	if downloadID == "" && infoHash != "" {
		downloadID = strings.ToUpper(infoHash)
	}
	if infoHash == "" && release.Protocol == domain.ProtocolTorrent && isHexHash(downloadID) {
		infoHash = strings.ToUpper(downloadID)
	}
	return submittedGrab{cfg: entry.cfg, category: category, downloadID: downloadID, infoHash: infoHash}, nil
}

// grabRecord is what a submitted grab's history rows and job record.
type grabRecord struct {
	now                          time.Time
	qualJSON, langJSON, dataJSON string
	grab                         grabInfo
}

// recordOf is the record of a submitted grab of release, at quality and
// in langs; extra adds to the history data.
func (s *Service) recordOf(mediaType domain.MediaType, g submittedGrab, release domain.ReleaseInfo, quality domain.QualityModel, langs []domain.Language, extra map[string]string) (grabRecord, error) {
	noun := grabNoun(mediaType)
	r := grabRecord{now: s.nowFn().UTC()}
	qualJSON, err := json.Marshal(quality)
	if err != nil {
		return grabRecord{}, fmt.Errorf("marshal grabbed %squality: %w", noun, err)
	}
	langJSON, err := json.Marshal(langs)
	if err != nil {
		return grabRecord{}, fmt.Errorf("marshal grabbed %slanguages: %w", noun, err)
	}

	dataMap := map[string]string{
		"indexer":          release.Indexer,
		"downloadClient":   g.cfg.Name,
		"downloadClientId": strconv.FormatInt(g.cfg.ID, 10),
		"guid":             release.GUID,
		"protocol":         string(release.Protocol),
	}
	if g.infoHash != "" {
		dataMap["torrentInfoHash"] = strings.ToUpper(g.infoHash)
	}
	if !release.PublishDate.IsZero() {
		dataMap["publishedDate"] = release.PublishDate.UTC().Format(time.RFC3339)
	}
	for k, v := range extra {
		dataMap[k] = v
	}
	dataJSON, err := json.Marshal(dataMap)
	if err != nil {
		return grabRecord{}, fmt.Errorf("marshal grabbed %shistory data: %w", noun, err)
	}
	r.qualJSON, r.langJSON, r.dataJSON = string(qualJSON), string(langJSON), string(dataJSON)
	r.grab = grabInfo{
		Title: release.Title, GUID: release.GUID, InfoHash: strings.ToUpper(g.infoHash),
		PublishedDate: dataMap["publishedDate"], Languages: langs,
	}
	return r, nil
}
