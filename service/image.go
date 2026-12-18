package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/url"
	"path"
	"runtime"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"

	"golang.org/x/image/webp"
	"golang.org/x/sync/semaphore"
)

// return image.Config, format, clean base64 string, error
func DecodeBase64ImageData(base64String string) (image.Config, string, string, error) {
	return decodeBase64ImageData(base64String, false)
}

func decodeBase64ImageData(base64String string, allowSVG bool) (image.Config, string, string, error) {
	// 去除base64数据的URL前缀（如果有）
	if idx := strings.Index(base64String, ","); idx != -1 {
		base64String = base64String[idx+1:]
	}

	if len(base64String) == 0 {
		return image.Config{}, "", "", errors.New("base64 string is empty")
	}

	// 将base64字符串解码为字节切片
	decodedData, err := base64.StdEncoding.DecodeString(base64String)
	if err != nil {
		fmt.Println("Error: Failed to decode base64 string")
		return image.Config{}, "", "", fmt.Errorf("failed to decode base64 string: %s", err.Error())
	}

	// File delivery accepts SVG, while pixel-based callers need real dimensions.
	if allowSVG && isSVGDocument(decodedData) {
		return image.Config{}, "svg+xml", base64String, nil
	}
	reader := bytes.NewReader(decodedData)
	config, format, err := getImageConfig(reader)
	return config, format, base64String, err
}

func isSVGDocument(data []byte) bool {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if len(data) == 0 || data[0] != '<' {
		return false
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	found := false
	for {
		token, err := decoder.Token()
		if err != nil {
			return err == io.EOF && found
		}
		switch item := token.(type) {
		case xml.StartElement:
			if found || item.Name.Local != "svg" || (item.Name.Space != "" && item.Name.Space != "http://www.w3.org/2000/svg") {
				return false
			}
			if err := decoder.Skip(); err != nil {
				return false
			}
			found = true
		case xml.CharData:
			if len(bytes.TrimSpace(item)) > 0 {
				return false
			}
		}
	}
}

func DecodeBase64FileData(base64String string) (string, string, error) {
	if header, payload, ok := strings.Cut(base64String, ","); ok {
		base64String = payload
		if media, _, ok := strings.Cut(header, ";"); ok {
			if _, mimeType, ok := strings.Cut(media, ":"); ok {
				return mimeType, payload, nil
			}
		}
	}
	_, format, cleanBase64, err := decodeBase64ImageData(base64String, true)
	return "image/" + format, cleanBase64, err
}

func IsGeneratedImageURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != ""
}

// Resolve image paths against the configured channel, never against the caller's
// Host. An old task without a saved base can still pass its original path through.
func ResolveImageResultPath(base, ref string) (string, bool) {
	if ref == "" || strings.HasPrefix(ref, "//") || strings.Contains(ref, "\\") {
		return "", false
	}
	u, err := url.Parse(ref)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || strings.HasPrefix(u.Path, "//") || strings.ContainsAny(u.Path, "\\\r\n\x00") {
		return "", false
	}
	// The URL field also accepts raw base64 (JPEG often starts with /9j/).
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".heic", ".heif", ".svg", ".bmp":
	default:
		return "", false
	}
	if base == "" {
		return ref, true
	}
	origin, err := url.Parse(base)
	if err != nil || (origin.Scheme != "https" && origin.Scheme != "http") || origin.Hostname() == "" || origin.User != nil {
		return "", false
	}
	origin.Path = strings.TrimRight(origin.Path, "/") + "/"
	origin.RawPath, origin.RawQuery, origin.Fragment = "", "", ""
	return origin.ResolveReference(u).String(), true
}

// Bound concurrent base64 buffers and pixel decodes independently. A single
// maximum-size image can still run without competing with another large decode.
const maxGeneratedImagePixels = 8192 * 8192

var generatedImageSlots = make(chan struct{}, min(4, runtime.GOMAXPROCS(0)))
var generatedImagePixels = semaphore.NewWeighted(maxGeneratedImagePixels)

// DecodeGeneratedImageBase64 verifies a completed inline result before it can
// count toward settlement. A MIME declaration or a readable header is insufficient.
func DecodeGeneratedImageBase64(encoded string) (string, string, error) {
	return DecodeGeneratedImageBase64Context(context.Background(), encoded)
}

// Allow immediate validation of a result received just before disconnect, but
// never queue behind other decoders after the caller cancels.
func DecodeGeneratedImageBase64Context(ctx context.Context, encoded string) (string, string, error) {
	if len(encoded) >= 5 && strings.EqualFold(encoded[:5], "data:") {
		_, encoded, _ = strings.Cut(encoded, ",")
	}
	if encoded == "" {
		return "", "", errors.New("invalid generated image base64")
	}
	select {
	case generatedImageSlots <- struct{}{}:
	default:
		select {
		case generatedImageSlots <- struct{}{}:
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}
	defer func() { <-generatedImageSlots }()
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return "", "", errors.New("invalid generated image base64")
	}
	if isSVGDocument(data) {
		return "image/svg+xml", encoded, nil
	}
	if mime := detectHEIF(data); mime != "" {
		if _, _, ok := parseHEIFDimensions(data); ok && hasHEIFMediaData(data) {
			return mime, encoded, nil
		}
		return "", "", errors.New("incomplete generated HEIF image")
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", "", err
	}
	// Bound the decoder's allocation before decoding pixels, including 8K output.
	if config.Width <= 0 || config.Height <= 0 || config.Width > maxGeneratedImagePixels/config.Height {
		return "", "", errors.New("invalid generated image dimensions")
	}
	pixels := int64(config.Width * config.Height)
	if !generatedImagePixels.TryAcquire(pixels) {
		if err := generatedImagePixels.Acquire(ctx, pixels); err != nil {
			return "", "", err
		}
	}
	defer generatedImagePixels.Release(pixels)
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return "", "", fmt.Errorf("incomplete generated image: %w", err)
	}
	return "image/" + format, encoded, nil
}

// GetImageFromUrl 获取图片的类型和base64编码的数据
func GetImageFromUrl(url string) (mimeType string, data string, err error) {
	return GetImageFromUrlContext(context.Background(), url)
}

// GetImageFromUrlContext keeps both response headers and body reads cancellable.
func GetImageFromUrlContext(ctx context.Context, url string) (mimeType string, data string, err error) {
	resp, err := DoDownloadRequestContext(ctx, url)
	if err != nil {
		return "", "", fmt.Errorf("failed to download image: %w", err)
	}
	defer resp.Body.Close()

	// Check HTTP status code
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("failed to download image: HTTP %d", resp.StatusCode)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType != "application/octet-stream" && !strings.HasPrefix(contentType, "image/") {
		return "", "", fmt.Errorf("invalid content type: %s, required image/*", contentType)
	}
	maxImageSize := int64(constant.MaxFileDownloadMB * 1024 * 1024)

	// Check Content-Length if available
	if resp.ContentLength > maxImageSize {
		return "", "", fmt.Errorf("image size %d exceeds maximum allowed size of %d bytes", resp.ContentLength, maxImageSize)
	}

	// Use LimitReader to prevent reading oversized images
	limitReader := io.LimitReader(resp.Body, maxImageSize)
	buffer := &bytes.Buffer{}

	written, err := io.Copy(buffer, limitReader)
	if err != nil {
		return "", "", fmt.Errorf("failed to read image data: %w", err)
	}
	if written >= maxImageSize {
		return "", "", fmt.Errorf("image size exceeds maximum allowed size of %d bytes", maxImageSize)
	}

	data = base64.StdEncoding.EncodeToString(buffer.Bytes())
	mimeType = contentType

	// Handle application/octet-stream type
	if mimeType == "application/octet-stream" {
		_, format, _, err := DecodeBase64ImageData(data)
		if err != nil {
			return "", "", err
		}
		mimeType = "image/" + format
	}

	return mimeType, data, nil
}

func DecodeUrlImageData(imageUrl string) (image.Config, string, error) {
	response, err := DoDownloadRequest(imageUrl)
	if err != nil {
		common.SysLog(fmt.Sprintf("fail to get image from url: %s", err.Error()))
		return image.Config{}, "", err
	}
	defer response.Body.Close()

	if response.StatusCode != 200 {
		err = errors.New(fmt.Sprintf("fail to get image from url: %s", response.Status))
		return image.Config{}, "", err
	}

	mimeType := response.Header.Get("Content-Type")

	if mimeType != "application/octet-stream" && !strings.HasPrefix(mimeType, "image/") {
		return image.Config{}, "", fmt.Errorf("invalid content type: %s, required image/*", mimeType)
	}

	var readData []byte
	for _, limit := range []int64{1024 * 8, 1024 * 24, 1024 * 64} {
		common.SysLog(fmt.Sprintf("try to decode image config with limit: %d", limit))

		// 从response.Body读取更多的数据直到达到当前的限制
		additionalData := make([]byte, limit-int64(len(readData)))
		n, _ := io.ReadFull(response.Body, additionalData)
		readData = append(readData, additionalData[:n]...)

		// 使用io.MultiReader组合已经读取的数据和response.Body
		limitReader := io.MultiReader(bytes.NewReader(readData), response.Body)

		var config image.Config
		var format string
		config, format, err = getImageConfig(limitReader)
		if err == nil {
			return config, format, nil
		}
	}

	return image.Config{}, "", err // 返回最后一个错误
}

func getImageConfig(reader io.Reader) (image.Config, string, error) {
	// Read all data so we can retry with different decoders
	data, readErr := io.ReadAll(reader)
	if readErr != nil {
		return image.Config{}, "", fmt.Errorf("failed to read image data: %w", readErr)
	}

	// 读取图片的头部信息来获取图片尺寸
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err == nil {
		return config, format, nil
	}
	common.SysLog(fmt.Sprintf("fail to decode image config(gif, jpg, png): %s", err.Error()))

	config, err = webp.DecodeConfig(bytes.NewReader(data))
	if err == nil {
		return config, "webp", nil
	}
	common.SysLog(fmt.Sprintf("fail to decode image config(webp): %s", err.Error()))

	// Try HEIF/HEIC: parse ISOBMFF ispe box for dimensions
	if heifMime := detectHEIF(data); heifMime != "" {
		formatName := "heif"
		if heifMime == "image/heic" {
			formatName = "heic"
		}
		if w, h, ok := parseHEIFDimensions(data); ok {
			return image.Config{Width: w, Height: h}, formatName, nil
		}
		return image.Config{}, "", fmt.Errorf("failed to decode HEIF/HEIC image dimensions")
	}

	return image.Config{}, "", err
}
