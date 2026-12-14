package server

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// OpenAI Images 入站：POST /v1/images/generations（生图）、/v1/images/edits（改图）。官方 Codex CLI 的生图工具经网关时
// 发这两个（JSON，改图的图片是 images 里的 data URL）；改图另收 OpenAI SDK 的 multipart 表单，转成同样的 JSON（见
// editFormJSON）。请求体交给执行层，只派给能生图的账号，响应（Images 的 JSON）原样转发。没填模型时用上游默认的生图模型
// （见 upstream.Imager.ImageModel）。不支持流式生图。

// handleImages 返回生图（op 为 upstream.OpImageGeneration）或改图的处理函数。上游不能生图时回 404。
func (s *Service) handleImages(op upstream.Op) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		if !s.relay.CanImage() {
			inboundError(w, r, http.StatusNotFound, "image generation is not supported")
			return
		}
		body, ok := s.readImageBody(w, r, op, start)
		if !ok {
			return
		}
		in := gjson.ParseBytes(body)
		if !gjson.ValidBytes(body) || !in.IsObject() {
			inboundError(w, r, http.StatusBadRequest, "request body must be a JSON object")
			return
		}
		requested := strings.TrimSpace(in.Get("model").String())
		if requested == "" {
			requested = s.relay.ImageModel() // 没填模型时用上游默认的生图模型，请求体里的由适配补上
		}
		if in.Get("stream").Bool() {
			inboundError(w, r, http.StatusBadRequest, "stream: streaming image generation is not supported")
			return
		}
		model := s.resolveModel(requested)
		req := inboundRequest(r, requested, false)
		req.Op, req.Body, req.Model = op, body, model
		withTurnSession(&req, r)
		if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
			s.relay.RecordRejected(r.Context(), req, start, http.StatusForbidden,
				relay.KindModelNotAllowed, "model "+model+" is not allowed for this API key")
			modelNotAllowed(w, r, model)
			return
		}
		if s.quotaExceeded(w, r, req, start) {
			return
		}
		resp, err := s.relay.Generate(r.Context(), req)
		if err != nil {
			writeRelayError(w, r, err, model, false)
			return
		}
		defer resp.Close()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(resp.Status)
		_, _ = io.Copy(w, resp.Body)
	}
}

// withTurnSession 没有会话头时用 X-Codex-Turn-Metadata 里的 session_id 认对话：官方 Codex CLI 生图时带，等于对话请求的
// prompt_cache_key，执行层据此把生图派给对话正在用的账号。
func withTurnSession(req *relay.Request, r *http.Request) {
	if req.Session != "" {
		return
	}
	if id := strings.TrimSpace(gjson.Get(r.Header.Get("X-Codex-Turn-Metadata"), "session_id").String()); id != "" {
		req.Session, req.SessionSource = id, store.SessionCodexTurn
	}
}

// readImageBody 读 Images 的请求体：改图的 multipart 表单转成 JSON（见 editFormJSON），其余按 JSON 读（见 readInboundBody）。
// 失败时已写回 413 或 400。
func (s *Service) readImageBody(w http.ResponseWriter, r *http.Request, op upstream.Op, start time.Time) ([]byte, bool) {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if op != upstream.OpImageEdit || mt != "multipart/form-data" {
		return s.readInboundBody(w, r, start)
	}
	r.Body = http.MaxBytesReader(w, r.Body, inboundBodyLimit)
	mr, err := r.MultipartReader()
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, "read form: "+err.Error())
		return nil, false
	}
	body, err := editFormJSON(mr)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		msg := fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20)
		s.recordTooLarge(r, nil, start, msg)
		inboundError(w, r, http.StatusRequestEntityTooLarge, msg)
		return nil, false
	case err != nil:
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return nil, false
	}
	return body, true
}

// imageTypes 是改图收的图片格式（按内容判断）。
var imageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/webp": true}

// formNumbers、formBools 是表单里要转成数字、布尔的字段，其余文字字段原样转成字符串。
var (
	formNumbers = map[string]bool{"n": true, "output_compression": true, "partial_images": true}
	formBools   = map[string]bool{"stream": true}
)

// editFormJSON 把改图的 multipart 表单（OpenAI SDK 的写法）转成 JSON 对象：image（或 image[]，可以多张）按顺序转成
// images: [{"image_url":"data:…"}]，mask 转成 {"image_url":"data:…"}；字段按表单里第一次出现的顺序。图片只收 PNG、
// JPEG、WebP。
func editFormJSON(mr *multipart.Reader) ([]byte, error) {
	var keys []string
	fields := map[string][]byte{}
	var images []string
	put := func(k string, v []byte) {
		if _, ok := fields[k]; !ok {
			keys = append(keys, k)
		}
		fields[k] = v
	}
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := p.FormName()
		data, err := io.ReadAll(p)
		p.Close()
		if err != nil {
			return nil, err
		}
		switch {
		case name == "image" || name == "image[]" || name == "mask":
			url, err := dataURL(name, data)
			if err != nil {
				return nil, err
			}
			if name == "mask" {
				v := convert.Marshal(map[string]string{"image_url": url})
				put("mask", v)
				continue
			}
			images = append(images, url)
			put("images", nil)
		case name == "":
			continue
		case formNumbers[name]:
			n, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
			if err != nil {
				return nil, fmt.Errorf("%s: must be a number", name)
			}
			v := convert.Marshal(n)
			put(name, v)
		case formBools[name]:
			b, err := strconv.ParseBool(strings.TrimSpace(string(data)))
			if err != nil {
				return nil, fmt.Errorf("%s: must be a boolean", name)
			}
			v := convert.Marshal(b)
			put(name, v)
		default:
			v := convert.Marshal(string(data))
			put(name, v)
		}
	}
	if len(images) == 0 {
		return nil, errors.New("image: field required")
	}
	list := make([]map[string]string, 0, len(images))
	for _, u := range images {
		list = append(list, map[string]string{"image_url": u})
	}
	fields["images"] = convert.Marshal(list)
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		key := convert.Marshal(k)
		b.Write(key)
		b.WriteByte(':')
		b.Write(fields[k])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// dataURL 把表单里的图片转成 data URL；不是 PNG、JPEG、WebP 时报错。
func dataURL(field string, data []byte) (string, error) {
	typ := http.DetectContentType(data)
	if !imageTypes[typ] {
		return "", fmt.Errorf("%s: unsupported image type %s (use PNG, JPEG or WebP)", field, typ)
	}
	return "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}
