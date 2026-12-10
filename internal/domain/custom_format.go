package domain

import (
	"encoding/json"
	"errors"
	"fmt"
)

// IndexerFlag is a bitmask of Radarr indexer release flags matching IndexerFlags.cs.
type IndexerFlag uint32

const (
	IndexerFlagNone           IndexerFlag = 0
	IndexerFlagGFreeleech     IndexerFlag = 1
	IndexerFlagGHalfleech     IndexerFlag = 2
	IndexerFlagGDoubleUpload  IndexerFlag = 4
	IndexerFlagPTPGolden      IndexerFlag = 8
	IndexerFlagPTPApproved    IndexerFlag = 16
	IndexerFlagGInternal      IndexerFlag = 32
	IndexerFlagAHDInternal    IndexerFlag = 64
	IndexerFlagGScene         IndexerFlag = 128
	IndexerFlagGFreeleech75   IndexerFlag = 256
	IndexerFlagGFreeleech25   IndexerFlag = 512
	IndexerFlagAHDUserRelease IndexerFlag = 1024
	IndexerFlagNuked          IndexerFlag = 2048
)

const allValidIndexerFlags = IndexerFlagGFreeleech |
	IndexerFlagGHalfleech |
	IndexerFlagGDoubleUpload |
	IndexerFlagPTPGolden |
	IndexerFlagPTPApproved |
	IndexerFlagGInternal |
	IndexerFlagAHDInternal |
	IndexerFlagGScene |
	IndexerFlagGFreeleech75 |
	IndexerFlagGFreeleech25 |
	IndexerFlagAHDUserRelease |
	IndexerFlagNuked

// Has reports whether all bits in flag are present on f.
func (f IndexerFlag) Has(flag IndexerFlag) bool {
	return flag != 0 && (f&flag) == flag
}

// Valid reports whether f contains only recognized IndexerFlag bits.
func (f IndexerFlag) Valid() bool {
	return (f &^ allValidIndexerFlags) == 0
}

// CustomFormatSpecType discriminates Radarr Custom Format specification implementations.
type CustomFormatSpecType string

const (
	CustomFormatSpecReleaseTitle    CustomFormatSpecType = "ReleaseTitleSpecification"
	CustomFormatSpecReleaseGroup    CustomFormatSpecType = "ReleaseGroupSpecification"
	CustomFormatSpecEdition         CustomFormatSpecType = "EditionSpecification"
	CustomFormatSpecSource          CustomFormatSpecType = "SourceSpecification"
	CustomFormatSpecResolution      CustomFormatSpecType = "ResolutionSpecification"
	CustomFormatSpecQualityModifier CustomFormatSpecType = "QualityModifierSpecification"
	CustomFormatSpecLanguage        CustomFormatSpecType = "LanguageSpecification"
	CustomFormatSpecIndexerFlag     CustomFormatSpecType = "IndexerFlagSpecification"
	CustomFormatSpecSize            CustomFormatSpecType = "SizeSpecification"
	CustomFormatSpecYear            CustomFormatSpecType = "YearSpecification"
)

// CustomFormatSpecMeta holds fields shared by all Custom Format specifications.
type CustomFormatSpecMeta struct {
	Name           string               `json:"name"`
	Implementation CustomFormatSpecType `json:"implementation"`
	Negate         bool                 `json:"negate"`
	Required       bool                 `json:"required"`
}

// CustomFormatSpec is a sealed interface implemented by all 10 concrete Radarr specification types
// (with OriginalLanguage represented via LanguageSpecification where LanguageID == LanguageOriginal.ID).
type CustomFormatSpec interface {
	SpecType() CustomFormatSpecType
	Meta() CustomFormatSpecMeta
	Validate() error
	isCustomFormatSpec()
}

// ReleaseTitleSpecification matches a regex against the release title or filename.
type ReleaseTitleSpecification struct {
	Name     string `json:"name"`
	Negate   bool   `json:"negate"`
	Required bool   `json:"required"`
	Pattern  string `json:"value"`
}

func (s ReleaseTitleSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecReleaseTitle
}

func (s ReleaseTitleSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecReleaseTitle,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s ReleaseTitleSpecification) Validate() error {
	if s.Pattern == "" {
		return errors.New("release title specification requires non-empty pattern")
	}
	return nil
}

func (ReleaseTitleSpecification) isCustomFormatSpec() {}

// ReleaseGroupSpecification matches a regex against the parsed release group.
type ReleaseGroupSpecification struct {
	Name     string `json:"name"`
	Negate   bool   `json:"negate"`
	Required bool   `json:"required"`
	Pattern  string `json:"value"`
}

func (s ReleaseGroupSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecReleaseGroup
}

func (s ReleaseGroupSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecReleaseGroup,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s ReleaseGroupSpecification) Validate() error {
	if s.Pattern == "" {
		return errors.New("release group specification requires non-empty pattern")
	}
	return nil
}

func (ReleaseGroupSpecification) isCustomFormatSpec() {}

// EditionSpecification matches a regex against the parsed movie edition.
type EditionSpecification struct {
	Name     string `json:"name"`
	Negate   bool   `json:"negate"`
	Required bool   `json:"required"`
	Pattern  string `json:"value"`
}

func (s EditionSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecEdition
}

func (s EditionSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecEdition,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s EditionSpecification) Validate() error {
	if s.Pattern == "" {
		return errors.New("edition specification requires non-empty pattern")
	}
	return nil
}

func (EditionSpecification) isCustomFormatSpec() {}

// SourceSpecification matches the quality source (e.g., bluray, webdl).
type SourceSpecification struct {
	Name           string        `json:"name"`
	Negate         bool          `json:"negate"`
	Required       bool          `json:"required"`
	Source         QualitySource `json:"value"`
	DistinguishRaw bool          `json:"distinguishRaw,omitempty"`
}

// NewSonarrSourceSpecification builds a SourceSpecification using Sonarr's source semantics,
// where ordinary TV and Blu-ray distinguish raw/remux variants from non-raw releases.
func NewSonarrSourceSpecification(name string, negate, required bool, src QualitySource) SourceSpecification {
	return SourceSpecification{
		Name:           name,
		Negate:         negate,
		Required:       required,
		Source:         src,
		DistinguishRaw: src == QualitySourceTV || src == QualitySourceBluray,
	}
}

func (s SourceSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecSource
}

func (s SourceSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecSource,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s SourceSpecification) Validate() error {
	if !s.Source.ValidForCustomFormat() {
		return fmt.Errorf("invalid quality source %q", s.Source)
	}
	return nil
}

func (SourceSpecification) isCustomFormatSpec() {}

// ResolutionSpecification matches the video resolution (e.g., 720, 1080, 2160).
type ResolutionSpecification struct {
	Name       string `json:"name"`
	Negate     bool   `json:"negate"`
	Required   bool   `json:"required"`
	Resolution int    `json:"value"`
}

func (s ResolutionSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecResolution
}

func (s ResolutionSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecResolution,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s ResolutionSpecification) Validate() error {
	switch s.Resolution {
	case 0, 360, 480, 540, 576, 720, 1080, 2160:
		return nil
	default:
		return fmt.Errorf("invalid resolution %d", s.Resolution)
	}
}

func (ResolutionSpecification) isCustomFormatSpec() {}

// QualityModifierSpecification matches a quality modifier (e.g., remux, screener).
type QualityModifierSpecification struct {
	Name     string          `json:"name"`
	Negate   bool            `json:"negate"`
	Required bool            `json:"required"`
	Modifier QualityModifier `json:"value"`
}

func (s QualityModifierSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecQualityModifier
}

func (s QualityModifierSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecQualityModifier,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s QualityModifierSpecification) Validate() error {
	if !s.Modifier.Valid() {
		return fmt.Errorf("invalid quality modifier %q", s.Modifier)
	}
	return nil
}

func (QualityModifierSpecification) isCustomFormatSpec() {}

// LanguageSpecification matches a language or OriginalLanguage when LanguageID == LanguageOriginal.ID (-2).
type LanguageSpecification struct {
	Name           string `json:"name"`
	Negate         bool   `json:"negate"`
	Required       bool   `json:"required"`
	LanguageID     int    `json:"value"`
	ExceptLanguage bool   `json:"exceptLanguage"`
}

// NewOriginalLanguageSpecification builds a LanguageSpecification targeting the media's original language.
func NewOriginalLanguageSpecification(name string, exceptLanguage, negate, required bool) LanguageSpecification {
	return LanguageSpecification{
		Name:           name,
		Negate:         negate,
		Required:       required,
		LanguageID:     LanguageOriginal.ID,
		ExceptLanguage: exceptLanguage,
	}
}

// IsOriginalLanguage reports whether this spec resolves against the item's original language.
func (s LanguageSpecification) IsOriginalLanguage() bool {
	return s.LanguageID == LanguageOriginal.ID
}

func (s LanguageSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecLanguage
}

func (s LanguageSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecLanguage,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s LanguageSpecification) Validate() error {
	if _, ok := LanguageByID(s.LanguageID); !ok {
		return fmt.Errorf("invalid language id %d", s.LanguageID)
	}
	return nil
}

func (LanguageSpecification) isCustomFormatSpec() {}

// IndexerFlagSpecification matches an indexer flag bitmask.
type IndexerFlagSpecification struct {
	Name     string      `json:"name"`
	Negate   bool        `json:"negate"`
	Required bool        `json:"required"`
	Flag     IndexerFlag `json:"value"`
}

func (s IndexerFlagSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecIndexerFlag
}

func (s IndexerFlagSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecIndexerFlag,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s IndexerFlagSpecification) Validate() error {
	if s.Flag == 0 || !s.Flag.Valid() {
		return fmt.Errorf("invalid indexer flag %d", s.Flag)
	}
	return nil
}

func (IndexerFlagSpecification) isCustomFormatSpec() {}

// SizeSpecification matches a release size range in gigabytes (exclusive min, inclusive max).
type SizeSpecification struct {
	Name     string  `json:"name"`
	Negate   bool    `json:"negate"`
	Required bool    `json:"required"`
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
}

func (s SizeSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecSize
}

func (s SizeSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecSize,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s SizeSpecification) Validate() error {
	if s.Min < 0 || s.Max <= s.Min {
		return fmt.Errorf("invalid size range [%v, %v]", s.Min, s.Max)
	}
	return nil
}

func (SizeSpecification) isCustomFormatSpec() {}

// YearSpecification matches a release/movie year range (inclusive).
type YearSpecification struct {
	Name     string `json:"name"`
	Negate   bool   `json:"negate"`
	Required bool   `json:"required"`
	Min      int    `json:"min"`
	Max      int    `json:"max"`
}

func (s YearSpecification) SpecType() CustomFormatSpecType {
	return CustomFormatSpecYear
}

func (s YearSpecification) Meta() CustomFormatSpecMeta {
	return CustomFormatSpecMeta{
		Name:           s.Name,
		Implementation: CustomFormatSpecYear,
		Negate:         s.Negate,
		Required:       s.Required,
	}
}

func (s YearSpecification) Validate() error {
	if s.Min <= 0 || s.Max < s.Min {
		return fmt.Errorf("invalid year range [%d, %d]", s.Min, s.Max)
	}
	return nil
}

func (YearSpecification) isCustomFormatSpec() {}

// CustomFormatSpecification wraps a concrete CustomFormatSpec for lossless JSON round-tripping.
type CustomFormatSpecification struct {
	Spec CustomFormatSpec
}

// MarshalJSON encodes the concrete specification alongside its implementation discriminator.
func (w CustomFormatSpecification) MarshalJSON() ([]byte, error) {
	if w.Spec == nil {
		return []byte("null"), nil
	}

	raw, err := json.Marshal(w.Spec)
	if err != nil {
		return nil, err
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	implBytes, err := json.Marshal(w.Spec.SpecType())
	if err != nil {
		return nil, err
	}
	obj["implementation"] = implBytes
	return json.Marshal(obj)
}

// UnmarshalJSON decodes a CustomFormatSpecification based on its implementation field.
func (w *CustomFormatSpecification) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		w.Spec = nil
		return nil
	}

	var header struct {
		Implementation CustomFormatSpecType `json:"implementation"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return err
	}

	switch header.Implementation {
	case CustomFormatSpecReleaseTitle:
		var s ReleaseTitleSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecReleaseGroup:
		var s ReleaseGroupSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecEdition:
		var s EditionSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecSource:
		var s SourceSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecResolution:
		var s ResolutionSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecQualityModifier:
		var s QualityModifierSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecLanguage:
		var s LanguageSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecIndexerFlag:
		var s IndexerFlagSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecSize:
		var s SizeSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	case CustomFormatSpecYear:
		var s YearSpecification
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		w.Spec = s
	default:
		return fmt.Errorf("unknown custom format specification implementation %q", header.Implementation)
	}
	return nil
}

// CustomFormat represents a named set of Custom Format specifications.
type CustomFormat struct {
	ID                              int64                       `json:"id"`
	Name                            string                      `json:"name"`
	IncludeCustomFormatWhenRenaming bool                        `json:"includeCustomFormatWhenRenaming"`
	Specifications                  []CustomFormatSpecification `json:"specifications"`
}

// QualityProfileItem represents either a single Quality or a named group of Qualities in a QualityProfile.
type QualityProfileItem struct {
	ID      int                  `json:"id,omitempty"`
	Name    string               `json:"name,omitempty"`
	Quality *Quality             `json:"quality,omitempty"`
	Items   []QualityProfileItem `json:"items,omitempty"`
	Allowed bool                 `json:"allowed"`
}

// ProfileFormatItem pairs a CustomFormat ID with its score inside a QualityProfile.
type ProfileFormatItem struct {
	FormatID   int64  `json:"formatId"`
	FormatName string `json:"formatName,omitempty"`
	Score      int    `json:"score"`
}

// QualityProfile defines allowed qualities, cutoff, and Custom Format scoring thresholds.
type QualityProfile struct {
	ID                    int64                `json:"id"`
	Name                  string               `json:"name"`
	UpgradeAllowed        bool                 `json:"upgradeAllowed"`
	Cutoff                int                  `json:"cutoff"`
	Items                 []QualityProfileItem `json:"items"`
	MinFormatScore        int                  `json:"minFormatScore"`
	CutoffFormatScore     int                  `json:"cutoffFormatScore"`
	MinUpgradeFormatScore int                  `json:"minUpgradeFormatScore"`
	FormatItems           []ProfileFormatItem  `json:"formatItems"`
	Language              Language             `json:"language"`
}
