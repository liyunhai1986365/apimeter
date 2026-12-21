package imageconv

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type readerOnlyStorage struct{ common.BodyStorage }

func (readerOnlyStorage) Bytes() ([]byte, error) {
	return nil, errors.New("multipart must not materialize the whole body")
}

func TestMultipartReaderReplaysAndRemovesTemporaryFilesOnError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	old := constant.MaxFileDownloadMB
	constant.MaxFileDownloadMB = 1
	t.Cleanup(func() { constant.MaxFileDownloadMB = old })
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	require.NoError(t, writer.WriteField("model", "test"))
	part, err := writer.CreateFormFile("unrelated", "large.bin")
	require.NoError(t, err)
	_, err = part.Write(make([]byte, (1<<20)+1))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	store, err := common.CreateBodyStorage(buf.Bytes())
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, readerOnlyStorage{store})
	defer common.CleanupBodyStorage(c)
	var model struct{ Model string }
	require.NoError(t, common.UnmarshalBodyReusable(c, &model))
	require.Equal(t, "test", model.Model)
	c.Request.Header.Set("Content-Type", "multipart/form-data; boundary=replaced")
	for range 2 {
		_, err = MultipartImageURLs(c)
		require.ErrorContains(t, err, "image is required")
		files, err := filepath.Glob(filepath.Join(dir, "multipart-*"))
		require.NoError(t, err)
		require.Empty(t, files)
		n, err := io.Copy(io.Discard, c.Request.Body)
		require.NoError(t, err)
		require.EqualValues(t, buf.Len(), n)
	}
}
