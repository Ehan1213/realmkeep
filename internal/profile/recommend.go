package profile

import (
	"fmt"
	"math"

	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
)

// Recommend derives storage paths, OS RAM reserve, and per-game resource caps using
// the embedded game catalog manifests.
func (p *LinuxProfiler) Recommend(prof *core.HostProfile) (*core.ProfileRecommendation, error) {
	return recommendWithEmbeddedCatalog(prof)
}

func recommendWithEmbeddedCatalog(prof *core.HostProfile) (*core.ProfileRecommendation, error) {
	reg, err := catalog.NewRegistry()
	if err != nil {
		return RecommendWithCatalog(prof, defaultGameManifests())
	}
	games, err := reg.ListGames()
	if err != nil {
		return RecommendWithCatalog(prof, defaultGameManifests())
	}
	return RecommendWithCatalog(prof, games)
}

// RecommendWithCatalog combines baseline host path/RAM sizing with catalog-specific GameCaps.
func RecommendWithCatalog(p *core.HostProfile, games []core.GameManifest) (*core.ProfileRecommendation, error) {
	rec, err := RecommendBaseline(p)
	if err != nil {
		return nil, err
	}

	if rec.GameCaps == nil {
		rec.GameCaps = make(map[string]core.GameResourceCap, len(games))
	}

	cpuLimit := computeCPULimit(p.CPUCores)
	usable := rec.UsableGameRAMMB

	for _, g := range games {
		if g.ID == "" {
			continue
		}
		rec.GameCaps[g.ID] = computeGameCap(g, usable, cpuLimit)
	}

	return rec, nil
}

func computeCPULimit(cores int) float64 {
	if cores <= 0 {
		return 2.0
	}
	usable := float64(cores)
	if usable > 1 {
		usable -= 1.0
	}
	if usable > 6.0 {
		usable = 6.0
	}
	return math.Round(usable*10) / 10
}

func computeGameCap(g core.GameManifest, usableRAMMB int64, cpuLimit float64) core.GameResourceCap {
	reserve := g.RAMFormula.BaseMB
	if reserve <= 0 {
		reserve = 512
	}
	limit := g.RAMFormula.RecommendedMB
	if limit <= 0 {
		limit = reserve
	}
	if limit < reserve {
		limit = reserve
	}

	if usableRAMMB <= 0 {
		reserve = 0
		limit = 0
	} else {
		if reserve > usableRAMMB {
			reserve = usableRAMMB
		}
		if limit > usableRAMMB {
			limit = usableRAMMB
		}
		if limit < reserve {
			limit = reserve
		}
	}

	var warning string
	if g.RAMFormula.WarningBelow > 0 && usableRAMMB < g.RAMFormula.WarningBelow {
		warning = g.RAMFormula.WarningText
		if warning == "" {
			warning = fmt.Sprintf("Usable RAM (%d MB) is below %s minimum recommended (%d MB).", usableRAMMB, g.ID, g.RAMFormula.WarningBelow)
		}
	} else if g.RAMFormula.RecommendedMB > 0 && usableRAMMB < g.RAMFormula.RecommendedMB {
		warning = g.RAMFormula.WarningText
		if warning == "" {
			warning = fmt.Sprintf("Usable RAM (%d MB) is below %s recommended %d MB.", usableRAMMB, g.ID, g.RAMFormula.RecommendedMB)
		}
	}

	return core.GameResourceCap{
		GameID:           g.ID,
		RAMReservationMB: reserve,
		RAMLimitMB:       limit,
		CPULimit:         cpuLimit,
		Warning:          warning,
	}
}

func defaultGameManifests() []core.GameManifest {
	return []core.GameManifest{
		{
			ID: "minecraft",
			RAMFormula: core.RAMFormula{
				BaseMB:        2048,
				PerPlayerMB:   256,
				RecommendedMB: 4096,
				WarningBelow:  2048,
				WarningText:   "Minecraft Java servers typically need at least 2 GB RAM; modded servers need 4-8 GB.",
			},
		},
		{
			ID: "palworld",
			RAMFormula: core.RAMFormula{
				BaseMB:        6144,
				PerPlayerMB:   512,
				RecommendedMB: 12288,
				WarningBelow:  8192,
				WarningText:   "Palworld typically consumes 8-16+ GB RAM; consider enabling swap or stopping idle servers.",
			},
		},
		{
			ID: "dragonwilds",
			RAMFormula: core.RAMFormula{
				BaseMB:        2048,
				PerPlayerMB:   1024,
				RecommendedMB: 6144,
				WarningBelow:  4096,
				WarningText:   "Dragonwilds uses roughly 2 GB base RAM plus 1 GB per connected player.",
			},
		},
		{
			ID: "dummy",
			RAMFormula: core.RAMFormula{
				BaseMB:        32,
				PerPlayerMB:   8,
				RecommendedMB: 64,
				WarningBelow:  16,
			},
		},
	}
}
