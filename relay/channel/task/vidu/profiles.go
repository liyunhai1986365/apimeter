package vidu

import "github.com/QuantumNous/new-api/constant"

type profile struct {
	min, max, duration int
	resolutions        []string
}

var (
	q3           = profile{1, 16, 5, []string{"720p", "540p", "1080p"}}
	q3Fast       = profile{1, 16, 5, []string{"720p", "1080p"}}
	q3Ref        = profile{3, 16, 5, []string{"720p", "540p", "1080p"}}
	q3Scene      = profile{3, 15, 5, []string{"720p", "1080p"}}
	q4           = profile{3, 16, 5, []string{"720p", "540p", "1080p", "2K", "4K"}}
	viduProfiles = map[string]map[string]profile{
		constant.TaskActionTextGenerate:      {"viduq4-preview": q4, "viduq3-pro": q3, "viduq3-turbo": q3},
		constant.TaskActionGenerate:          {"viduq4-preview": q4, "viduq3-pro": q3, "viduq3-turbo": q3, "viduq3-pro-fast": q3Fast},
		constant.TaskActionFirstTailGenerate: {"viduq4-preview": q4, "viduq3-pro": q3, "viduq3-turbo": q3, "viduq3-pro-fast": q3Fast},
		constant.TaskActionReferenceGenerate: {"viduq4-preview": q4, "viduq3": q3Ref, "viduq3-turbo": q3Ref, "viduq3-mix": q3Scene, "viduq3-ad": q3Scene, "viduq3-drama": {2, 16, 8, []string{"1080p", "720p"}}},
	}
)
