package configurable

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Walk the documented media objects only. Prompt text and unrelated strings
// can contain "asset://" literally and must never be rewritten.
func SandAssetReferences(body []byte) map[string]string {
	refs := make(map[string]string)
	for _, collection := range []string{"parts", "content"} {
		for i, item := range gjson.GetBytes(body, collection).Array() {
			for _, media := range []string{"image", "video", "audio", "image_url", "video_url", "audio_url"} {
				for _, field := range []string{"assetId", "url"} {
					name := media + "." + field
					value := item.Get(name)
					if !value.Exists() {
						continue
					}
					id := value.String()
					if field == "url" {
						raw := strings.TrimSpace(id)
						if !strings.HasPrefix(strings.ToLower(raw), "asset://") {
							continue
						}
						id = raw[len("asset://"):]
					}
					refs[fmt.Sprintf("%s.%d.%s", collection, i, name)] = id
				}
			}
		}
	}
	return refs
}

func RewriteSandAssetReferences(body []byte, aliases map[string]string) ([]byte, error) {
	for path, id := range SandAssetReferences(body) {
		upstream := aliases[id]
		if upstream == "" {
			return nil, fmt.Errorf("unknown Sand asset reference")
		}
		if strings.HasSuffix(path, ".url") {
			upstream = "asset://" + upstream
		}
		var err error
		body, err = sjson.SetBytes(body, path, upstream)
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}
