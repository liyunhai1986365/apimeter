package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func init() {
	service.PollSandBatch = func(ctx context.Context, task *model.Task) error {
		if task.AwaitingBilling() {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		_, err := refreshSandBatch(ctx, task)
		return err
	}
}

func batchForToken(c *gin.Context) (*model.Task, bool) {
	task, found, err := model.GetByTaskId(c.GetInt("id"), c.Param("batch_id"))
	if err != nil {
		sandBatchError(c, 500, err)
		return nil, false
	}
	if !found || task.Platform != model.SandBatchPlatform || task.PrivateData.SandBatch == nil || task.TokenId != c.GetInt("token_id") || !batchModelAllowed(c, task.Properties.OriginModelName) {
		sandBatchError(c, 404, errors.New("batch not found"))
		return nil, false
	}
	for _, name := range task.PrivateData.SandBatch.Models {
		if !batchModelAllowed(c, name) {
			sandBatchError(c, 404, errors.New("batch not found"))
			return nil, false
		}
	}
	if task.AwaitingBilling() {
		c.Header("Retry-After", "15")
		sandBatchError(c, 503, errors.New("batch awaiting billing"))
		return nil, false
	}
	return task, true
}

type batchUpstreamError struct {
	status int
	body   []byte
	retry  string
}

func (e *batchUpstreamError) Error() string {
	return fmt.Sprintf("batch upstream returned %d", e.status)
}

func serveBatchReadError(c *gin.Context, err error) {
	var upstream *batchUpstreamError
	if errors.As(err, &upstream) {
		if upstream.retry != "" {
			c.Header("Retry-After", upstream.retry)
		}
		c.Data(upstream.status, "application/json", upstream.body)
		return
	}
	sandBatchError(c, 502, err)
}

func GetSandBatch(c *gin.Context) {
	task, ok := batchForToken(c)
	if !ok {
		return
	}
	body, err := refreshSandBatch(c.Request.Context(), task)
	if err != nil {
		serveBatchReadError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(200, "application/json", body)
}

func refreshSandBatch(ctx context.Context, task *model.Task) ([]byte, error) {
	if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return task.Data, nil
	}
	route := task.PrivateData.SandBatch
	if route == nil {
		return nil, errors.New("batch has no saved read route")
	}
	resp, err := fetchBatch(ctx, task, *route, service.SandBatchQuery)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readBatchEnvelope(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, &batchUpstreamError{resp.StatusCode, body, resp.Header.Get("Retry-After")}
	}
	if gjson.GetBytes(body, "id").Str != task.PrivateData.UpstreamTaskID {
		return nil, errors.New("batch receipt mismatch")
	}
	body, err = sjson.SetBytes(body, "id", task.TaskID)
	if err != nil {
		return nil, err
	}
	switch gjson.GetBytes(body, "status").Str {
	case "running":
		return body, nil
	case "finished":
	default:
		return nil, errors.New("unknown batch status")
	}
	reason := gjson.GetBytes(body, "finishReason").Str
	creditAll := route.Contract == model.SandXinglangBatch && (reason == "expired" || gjson.GetBytes(body, "error.message").Str != "")
	if !creditAll && reason != "completed" && reason != "expired" {
		return nil, errors.New("unknown batch finish reason")
	}
	var quota, seconds int
	if !creditAll {
		lines, err := model.SandBatchManifest(ctx, task.TaskID)
		if err != nil {
			return nil, err
		}
		results, err := fetchBatch(ctx, task, *route, service.SandBatchResult)
		if err != nil {
			return nil, err
		}
		defer results.Body.Close()
		if results.StatusCode != 200 {
			data, err := readBatchEnvelope(results.Body)
			if err != nil {
				return nil, err
			}
			return nil, &batchUpstreamError{results.StatusCode, data, results.Header.Get("Retry-After")}
		}
		err = eachBatchLine(results.Body, func(raw []byte) error {
			id := gjson.GetBytes(raw, "custom_id").Str
			quote, ok := lines[id]
			if !ok {
				return errors.New("unknown or repeated result custom_id")
			}
			delete(lines, id)
			switch gjson.GetBytes(raw, "status").Str {
			case "succeeded":
				if quote.Seconds <= 0 {
					return errors.New("successful batch row has no billable duration")
				}
				seconds += quote.Seconds
				quota += quote.Quota
			case "failed":
			default:
				return errors.New("invalid result status")
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(lines) > 0 {
			return nil, errors.New("incomplete batch result")
		}
		if route.Contract == model.SandXinglangBatch {
			declared := gjson.GetBytes(body, "result.succeededSeconds")
			count, err := strconv.Atoi(declared.Raw)
			if err != nil || seconds != count {
				return nil, errors.New("result.succeededSeconds disagrees with successful manifest lines")
			}
		}
	}
	if err = service.SettleSandBatch(ctx, task, body, quota, seconds); err != nil {
		return nil, err
	}
	return task.Data, nil
}

func DownloadSandBatch(c *gin.Context) {
	task, ok := batchForToken(c)
	if !ok {
		return
	}
	body, err := refreshSandBatch(c.Request.Context(), task)
	if err != nil {
		serveBatchReadError(c, err)
		return
	}
	read := task.PrivateData.SandBatch
	if read.Contract == model.SandXinglangBatch && gjson.GetBytes(body, "status").Str != "finished" {
		sandBatchError(c, 409, errors.New("batch is still running"))
		return
	}
	resp, err := fetchBatch(c.Request.Context(), task, *read, service.SandBatchResult)
	if err != nil {
		serveBatchReadError(c, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		data, e := readBatchEnvelope(resp.Body)
		if e != nil {
			serveBatchReadError(c, e)
			return
		}
		serveBatchReadError(c, &batchUpstreamError{resp.StatusCode, data, resp.Header.Get("Retry-After")})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="batch-`+task.TaskID+`-result.jsonl"`)
	c.Header("Content-Type", "application/x-ndjson; charset=utf-8")
	c.Status(http.StatusOK)
	err = eachBatchLine(resp.Body, func(line []byte) error {
		if _, err := c.Writer.Write(append(line, '\n')); err != nil {
			return err
		}
		c.Writer.Flush()
		return nil
	})
	if err == nil {
		return
	}
	if c.Writer.Written() {
		// Headers are committed. Abort the HTTP stream so an otherwise valid
		// prefix cannot be mistaken for the complete result.
		_ = c.Error(err)
		panic(http.ErrAbortHandler)
	}
	c.Header("Content-Disposition", "")
	c.Header("Content-Type", "")
	serveBatchReadError(c, err)
}
