package library

import (
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const preDigitalFallbackDelay = 90 * 24 * time.Hour

// CalculateStatus determines a movie's release status from its release dates at now,
// matching Radarr's Movie.cs lifecycle rules.
func CalculateStatus(inCinemas, digitalRelease, physicalRelease *time.Time, now time.Time) domain.MovieStatus {
	utcNow := now.UTC()
	if (digitalRelease != nil && !digitalRelease.UTC().After(utcNow)) ||
		(physicalRelease != nil && !physicalRelease.UTC().After(utcNow)) {
		return domain.MovieStatusReleased
	}
	if inCinemas != nil && !inCinemas.UTC().After(utcNow) {
		return domain.MovieStatusInCinemas
	}
	if inCinemas != nil || digitalRelease != nil || physicalRelease != nil {
		return domain.MovieStatusAnnounced
	}
	return domain.MovieStatusTBA
}

// IsAvailable reports whether movie satisfies its MinimumAvailability plus availabilityDelayDays at now,
// matching Radarr's Movie.IsAvailable rules.
func IsAvailable(movie domain.Movie, availabilityDelayDays int, now time.Time) bool {
	if movie.MinimumAvailability == domain.MovieStatusTBA ||
		movie.MinimumAvailability == domain.MovieStatusAnnounced ||
		movie.MinimumAvailability == "" {
		return true
	}

	var minDate time.Time
	hasDate := false

	if movie.MinimumAvailability == domain.MovieStatusInCinemas && movie.InCinemas != nil {
		minDate = *movie.InCinemas
		hasDate = true
	} else {
		switch {
		case movie.PhysicalRelease != nil && movie.DigitalRelease != nil:
			if movie.PhysicalRelease.Before(*movie.DigitalRelease) {
				minDate = *movie.PhysicalRelease
			} else {
				minDate = *movie.DigitalRelease
			}
			hasDate = true
		case movie.PhysicalRelease != nil:
			minDate = *movie.PhysicalRelease
			hasDate = true
		case movie.DigitalRelease != nil:
			minDate = *movie.DigitalRelease
			hasDate = true
		case movie.InCinemas != nil:
			minDate = movie.InCinemas.Add(preDigitalFallbackDelay)
			hasDate = true
		}
	}

	if !hasDate {
		return false
	}

	threshold := minDate.UTC().Add(time.Duration(availabilityDelayDays) * 24 * time.Hour)
	return !now.UTC().Before(threshold)
}
