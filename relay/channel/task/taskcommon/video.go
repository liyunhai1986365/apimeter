package taskcommon

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

func VideoDimensions(size string, aspects []string) (int, string, error) {
	w, h, ok := strings.Cut(strings.ToLower(size), "x")
	width, e1 := strconv.Atoi(w)
	height, e2 := strconv.Atoi(h)
	if !ok || e1 != nil || e2 != nil || width <= 0 || height <= 0 {
		return 0, "", fmt.Errorf("invalid video size %q", size)
	}
	value := float64(width) / float64(height)
	closest, best := "", math.Inf(1)
	for _, aspect := range aspects {
		a, b, _ := strings.Cut(aspect, ":")
		x, _ := strconv.Atoi(a)
		y, _ := strconv.Atoi(b)
		if distance := math.Abs(math.Log(value * float64(y) / float64(x))); distance < best {
			closest, best = aspect, distance
		}
	}
	return min(width, height), closest, nil
}

// VideoDuration accepts the OpenAI seconds spelling and the task API's duration.
func VideoDuration(req *relaycommon.TaskSubmitReq, fallback, minimum, maximum int) (int, error) {
	duration := fallback
	if req.Duration != nil {
		duration = *req.Duration
	}
	if req.Seconds != "" {
		n, err := strconv.Atoi(req.Seconds)
		if err != nil || (req.Duration != nil && n != duration) {
			return 0, fmt.Errorf("invalid or conflicting seconds and duration")
		}
		duration = n
	}
	if duration < minimum || duration > maximum {
		return 0, fmt.Errorf("duration must be between %d and %d seconds", minimum, maximum)
	}
	return duration, nil
}
