package notify

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

type plexNotifier struct {
	cfg      domain.NotificationConfig
	settings domain.PlexSettings
	baseURL  string
	client   *http.Client
	baseRed  *config.Redactor
	ownRed   *config.Redactor
	opts     options
}

func newPlexNotifier(cfg domain.NotificationConfig, settings domain.PlexSettings, o options) (*plexNotifier, error) {
	baseURL, err := BuildBaseURL(settings.Host, settings.Port, settings.UseSSL, settings.URLBase)
	if err != nil {
		return nil, fmt.Errorf("plex %q: %w", cfg.Name, err)
	}

	return &plexNotifier{
		cfg:      cfg,
		settings: settings,
		baseURL:  baseURL,
		client:   o.resolvedHTTPClient(),
		baseRed:  o.redactor,
		ownRed:   newSecretRedactor(settings.AuthToken),
		opts:     o,
	}, nil
}

func (p *plexNotifier) Config() domain.NotificationConfig {
	return p.cfg
}

func (p *plexNotifier) Test(ctx context.Context) error {
	_, err := p.fetchSections(ctx)
	return err
}

func (p *plexNotifier) Notify(ctx context.Context, event Event) error {
	if event.Type == EventTest {
		return p.Test(ctx)
	}
	if !p.settings.UpdateLibrary {
		return nil
	}
	if !isLibraryUpdateEvent(event.Type) {
		return nil
	}

	sections, err := p.fetchSections(ctx)
	if err != nil {
		return err
	}

	targetSectionType := "movie"
	if event.isSeriesEvent() {
		targetSectionType = "show"
	}

	var matchedTypeSections []plexSection
	for _, s := range sections {
		if strings.EqualFold(s.Type, targetSectionType) {
			matchedTypeSections = append(matchedTypeSections, s)
		}
	}
	if len(matchedTypeSections) == 0 {
		return fmt.Errorf("plex %q: no %s library sections found", p.cfg.Name, targetSectionType)
	}

	mappedPath := p.resolveMappedPath(event)
	targetSections := matchPlexSections(matchedTypeSections, mappedPath)

	for _, sec := range targetSections {
		if err := p.refreshSection(ctx, sec.Key, mappedPath); err != nil {
			return err
		}
	}
	return nil
}

func (p *plexNotifier) resolveMappedPath(event Event) string {
	rawPath := resolveEventMediaPath(event)
	return applyPathMapping(rawPath, p.settings.MapFrom, p.settings.MapTo)
}

func resolveEventMediaPath(event Event) string {
	switch {
	case event.Movie != nil && event.Movie.Path != "":
		return event.Movie.Path
	case event.MovieFile != nil && event.MovieFile.Path != "":
		return filepath.Dir(event.MovieFile.Path)
	case event.Series != nil && event.Series.Path != "":
		return event.Series.Path
	case event.EpisodeFile != nil && event.EpisodeFile.Path != "":
		return filepath.Dir(event.EpisodeFile.Path)
	case len(event.DeletedEpisodeFiles) > 0 && event.DeletedEpisodeFiles[0].Path != "":
		return filepath.Dir(event.DeletedEpisodeFiles[0].Path)
	default:
		return ""
	}
}

func (p *plexNotifier) headers() map[string]string {
	h := map[string]string{
		"Accept": "application/json",
	}
	if p.settings.AuthToken != "" {
		h["X-Plex-Token"] = p.settings.AuthToken
	}
	return h
}

func (p *plexNotifier) fetchSections(ctx context.Context) ([]plexSection, error) {
	targetURL := p.baseURL + "/library/sections"
	status, body, err := doJSONRequestWithLimit(ctx, p.client, http.MethodGet, targetURL, nil, p.headers(), "", "", maxResponseBodyBytes)
	if err != nil {
		return nil, combineRedactor(p.baseRed, p.ownRed, fmt.Errorf("plex %q request failed: %w", p.cfg.Name, err))
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return nil, combineRedactor(p.baseRed, p.ownRed, fmt.Errorf("plex %q: %w", p.cfg.Name, err))
	}

	sections, err := parsePlexSections(body)
	if err != nil {
		return nil, combineRedactor(p.baseRed, p.ownRed, fmt.Errorf("plex %q parse sections: %w", p.cfg.Name, err))
	}
	return sections, nil
}

func (p *plexNotifier) refreshSection(ctx context.Context, sectionKey, mappedPath string) error {
	targetURL := fmt.Sprintf("%s/library/sections/%s/refresh", p.baseURL, url.PathEscape(sectionKey))
	if mappedPath != "" {
		q := url.Values{}
		q.Set("path", mappedPath)
		targetURL += "?" + q.Encode()
	}

	status, body, err := doJSONRequest(ctx, p.client, http.MethodGet, targetURL, nil, p.headers(), "", "")
	if err != nil {
		return combineRedactor(p.baseRed, p.ownRed, fmt.Errorf("plex %q refresh failed: %w", p.cfg.Name, err))
	}
	if err := checkHTTPStatus(status, body); err != nil {
		return combineRedactor(p.baseRed, p.ownRed, fmt.Errorf("plex %q refresh section %s: %w", p.cfg.Name, sectionKey, err))
	}
	return nil
}

type plexSection struct {
	Key       string         `json:"key" xml:"key,attr"`
	Title     string         `json:"title" xml:"title,attr"`
	Type      string         `json:"type" xml:"type,attr"`
	Locations []plexLocation `json:"Location" xml:"Location"`
}

type plexLocation struct {
	Path string `json:"path" xml:"path,attr"`
}

type plexSectionsJSON struct {
	MediaContainer struct {
		Directory []plexSection `json:"Directory"`
	} `json:"MediaContainer"`
}

type plexSectionsXML struct {
	XMLName   xml.Name      `xml:"MediaContainer"`
	Directory []plexSection `xml:"Directory"`
}

func parsePlexSections(data []byte) ([]plexSection, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "<") {
		var x plexSectionsXML
		if err := xml.Unmarshal(data, &x); err != nil {
			return nil, err
		}
		return x.Directory, nil
	}
	var j plexSectionsJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, err
	}
	return j.MediaContainer.Directory, nil
}

func matchPlexSections(sections []plexSection, mappedPath string) []plexSection {
	if mappedPath == "" {
		return sections
	}
	var matched []plexSection
	for _, sec := range sections {
		for _, loc := range sec.Locations {
			if pathWithinRoot(mappedPath, loc.Path) {
				matched = append(matched, sec)
				break
			}
		}
	}
	if len(matched) == 0 {
		return sections
	}
	return matched
}

func pathWithinRoot(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	cleanRoot := strings.TrimRight(root, "/\\")
	if cleanRoot == "" {
		return strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\`)
	}
	if path == cleanRoot {
		return true
	}
	return strings.HasPrefix(path, cleanRoot+"/") || strings.HasPrefix(path, cleanRoot+`\`)
}

func isLibraryUpdateEvent(t EventType) bool {
	switch t {
	case EventDownload,
		EventUpgrade,
		EventRename,
		EventMovieFileDelete,
		EventMovieDelete,
		EventSeriesDelete,
		EventEpisodeFileDelete,
		EventEpisodeFileDeleteForUpgrade:
		return true
	default:
		return false
	}
}
