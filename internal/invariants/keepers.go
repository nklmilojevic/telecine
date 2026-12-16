package invariants

import (
	"errors"
	"io/fs"
)

// checkKeepers reports I2 for every keeper whose content no longer exists
// under any root, unless the content superseding it is catalogued.
func checkKeepers(keepers []Keeper, catalog []catalogFile, scan rootScan) ([]Violation, error) {
	if len(keepers) == 0 {
		return nil, nil
	}
	present := make(map[string]struct{})
	for _, p := range scan.files {
		sum, err := hashFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		present[sum] = struct{}{}
	}
	// Catalog paths that are not regular files already fail I1; hashFile
	// rejects them without opening, so they count as absent here.
	catalogued := make(map[string]struct{})
	for _, f := range catalog {
		sum, err := hashFile(f.path)
		if err != nil {
			continue
		}
		catalogued[sum] = struct{}{}
		present[sum] = struct{}{}
	}

	var out []Violation
	for _, k := range keepers {
		if _, ok := present[k.SHA256]; ok {
			continue
		}
		if k.SupersededBy != "" {
			if _, ok := catalogued[k.SupersededBy]; ok {
				continue
			}
		}
		out = append(out, Violation{I2VerifiedKeeper, k.Name, "content no longer exists under any managed root"})
	}
	return out, nil
}
