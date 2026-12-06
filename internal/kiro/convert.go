package kiro

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

// Anthropic Messages → Kiro 请求（未实抓核对；只做常规生成，不含上下文压缩、联网搜索、结构化输出）。
// 不支持原生思考强度的旧模型不用提示词注入 <thinking_mode> 模拟思考（注入后模型会把思考写进正文），旧模型不思考。

const (
	originCLI = "KIRO_CLI"

	// Kiro 没有 system 字段，客户端的系统提示放在历史最前面，作为一问一答。
	clientSystemOpen  = "<client_system_prompt>"
	clientSystemClose = "</client_system_prompt>"
	clientSystemAck   = "Understood. I will follow the client system prompt above."

	// 历史里没拿到结果的工具调用（客户端中断等）补的结果。
	interruptedToolResult = "No result was received for this tool call; it was interrupted before it returned."
	// 历史里用过、这次没声明的工具补的占位定义（上游要求历史里的工具都有定义）。
	placeholderToolDescription = "Unavailable: this tool appeared earlier in the conversation but is not available now. Do not call it."

	toolNameMax        = 63
	toolUseIDMax       = 64
	toolDescriptionMax = 10000
)

// InvalidRequestError 表示客户端请求本身有问题，应回 400。
type InvalidRequestError struct{ Msg string }

func (e *InvalidRequestError) Error() string { return e.Msg }

func invalid(format string, args ...any) error {
	return &InvalidRequestError{Msg: fmt.Sprintf(format, args...)}
}

// workingDirectory 是 envState 里声明的工作目录：进程的当前目录（未实抓核对）。
var workingDirectory = func() string {
	if wd, err := os.Getwd(); err == nil && wd != "" {
		return wd
	}
	return "/"
}()

func currentEnv() envState {
	return envState{OperatingSystem: defaultOS, CurrentWorkingDirectory: workingDirectory}
}

// converter 记下转换过程中的工具名映射和去掉的内容。
type converter struct {
	toolNames map[string]string // 缩短后的名字 → 原名
	dropped   []string
}

// BuildRequest 把 Messages 请求转成 Kiro 请求。请求本身有问题时返回 *InvalidRequestError。
func BuildRequest(req *MessagesRequest) (*Request, error) {
	model, err := NormalizeModel(req.Model)
	if err != nil {
		return nil, invalid("%s", err)
	}
	msgs, err := normalizeRoles(req.Messages)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, invalid("messages: at least one message is required")
	}
	// 末尾是 assistant（续写）时丢掉它，从最后一条 user 重新生成：Kiro 不支持续写。
	if msgs[len(msgs)-1].Role == "assistant" {
		i := len(msgs) - 1
		for i >= 0 && msgs[i].Role != "user" {
			i--
		}
		if i < 0 {
			return nil, invalid("messages: at least one user message is required")
		}
		msgs = msgs[:i+1]
	}
	msgs = mergeTrailingUsers(msgs)

	c := &converter{toolNames: map[string]string{}}
	tools := c.convertTools(req.Tools)
	history, err := c.buildHistory(req, msgs[:len(msgs)-1], model)
	if err != nil {
		return nil, err
	}
	filterHistoricalToolResults(history)

	text, images, results := c.userContent(msgs[len(msgs)-1].Content)
	results, orphans := validateToolPairing(history, results)
	results = append(results, pairOrphanedToolUses(history, orphans)...)
	tools = appendPlaceholderTools(tools, history)

	ctx := &inputContext{EnvState: currentEnv(), Tools: tools, ToolResults: results}
	conv := conversationID(req, msgs)
	out := &Request{
		Model:          model,
		Thinking:       req.Thinking.enabled(),
		omitThinking:   req.Thinking.enabled() && req.Thinking.omitsText(model),
		ConversationID: conv,
		Dropped:        c.dropped,
		toolNames:      c.toolNames,
		clientModel:    req.Model,
		body: wireRequest{
			ConversationState: conversationState{
				AgentTaskType:   "vibe",
				ChatTriggerType: "MANUAL",
				CurrentMessage: currentMessage{UserInputMessage: userInputMessage{
					Content: text, ModelID: model, Origin: originCLI, Images: images, Context: ctx,
				}},
				ConversationID: conv,
				History:        history,
			},
			AdditionalModelRequestFields: reasoningFields(req, model),
		},
	}
	if f := out.body.AdditionalModelRequestFields; f != nil {
		if f.OutputConfig != nil {
			out.Effort = f.OutputConfig.Effort
		} else if f.Reasoning != nil {
			out.Effort = f.Reasoning.Effort
		}
	}
	out.InputEstimate = estimateRequestTokens(out.body)
	out.WebSearch = detectWebSearch(req)
	return out, nil
}

// normalizeRoles：role=system 的消息变成用 <system-reminder> 包住的 user 消息（没有文本的丢掉），
// 其它不认识的角色丢掉（Kiro 历史只有 user、assistant）。
func normalizeRoles(in []Message) ([]Message, error) {
	out := make([]Message, 0, len(in))
	for _, m := range in {
		switch m.Role {
		case "user", "assistant":
			out = append(out, m)
		case "system":
			var parts []string
			for _, b := range m.Content {
				if b.Type == "text" && b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
			if text := strings.Join(parts, "\n"); strings.TrimSpace(text) != "" {
				out = append(out, Message{Role: "user", Content: Content{{Type: "text", Text: "<system-reminder>\n" + text + "\n</system-reminder>"}}})
			}
		}
	}
	return out, nil
}

// mergeTrailingUsers 把末尾连续的 user 消息（典型：工具结果后面跟一条客户端提醒）合并成一条当前消息。
// 不合并的话倒数第二条 user 会进历史，历史又要求一问一答，只能补一条假的助手回复。
func mergeTrailingUsers(msgs []Message) []Message {
	i := len(msgs) - 1
	for i > 0 && msgs[i-1].Role == "user" {
		i--
	}
	if i == len(msgs)-1 {
		return msgs
	}
	merged := Message{Role: "user"}
	for _, m := range msgs[i:] {
		merged.Content = append(merged.Content, m.Content...)
	}
	return append(msgs[:i:i], merged)
}

// buildHistory 把当前消息之前的消息转成历史：连续同角色的合并，系统提示放最前面。
func (c *converter) buildHistory(req *MessagesRequest, msgs []Message, model string) ([]historyEntry, error) {
	var history []historyEntry
	if sys := req.System.Text(); strings.TrimSpace(sys) != "" {
		history = append(history,
			historyEntry{User: &userInputMessage{Content: clientSystemOpen + "\n" + sys + "\n" + clientSystemClose, Origin: originCLI}},
			historyEntry{Assistant: &assistantMessage{Content: clientSystemAck}})
	}
	finished := 0
	if !keepsPriorThinking(model) {
		finished = finishedAssistantTurns(req.Messages)
	}
	ordinal := 0
	for i := 0; i < len(msgs); {
		j := i
		for j < len(msgs) && msgs[j].Role == msgs[i].Role {
			j++
		}
		group := msgs[i:j]
		if msgs[i].Role == "user" {
			history = append(history, historyEntry{User: c.historyUser(group)})
		} else {
			keep := ordinal >= finished // 同一组连续的 assistant 在同一回合里，按第一条判定
			ordinal += len(group)
			history = append(history, historyEntry{Assistant: c.historyAssistant(group, keep)})
		}
		i = j
	}
	if n := len(history); n > 0 && history[n-1].User != nil {
		return nil, invalid("messages: history ends with a user message that has no assistant reply")
	}
	return history, nil
}

func (c *converter) historyUser(group []Message) *userInputMessage {
	var texts []string
	var images []kiroImage
	var results []toolResult
	for _, m := range group {
		t, im, r := c.userContent(m.Content)
		if t != "" {
			texts = append(texts, t)
		}
		images, results = append(images, im...), append(results, r...)
	}
	u := &userInputMessage{Content: strings.Join(texts, "\n"), Origin: originCLI, Images: images}
	if len(results) > 0 {
		u.Context = &inputContext{EnvState: currentEnv(), ToolResults: results}
	}
	return u
}

func (c *converter) historyAssistant(group []Message, keepThinking bool) *assistantMessage {
	var parts []string
	var uses []toolUse
	hadThinking := false
	for _, m := range group {
		var segments []string
		run := ""
		for _, b := range m.Content {
			switch b.Type {
			case "text":
				run += b.Text
			case "thinking", "redacted_thinking":
				if run != "" {
					segments, run = append(segments, run), ""
				}
				hadThinking = true
			case "tool_use":
				if b.ID == "" || b.Name == "" {
					continue
				}
				var input any = map[string]any{}
				if len(b.Input) > 0 {
					_ = json.Unmarshal(b.Input, &input)
				}
				uses = append(uses, toolUse{ToolUseID: mapToolUseID(b.ID), Name: c.mapToolName(b.Name), Input: input})
			}
		}
		if run != "" {
			segments = append(segments, run)
		}
		if s := strings.Join(segments, "\n\n"); strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	a := &assistantMessage{Content: strings.Join(parts, "\n\n"), ToolUses: uses}
	if a.Content == "" && (len(uses) > 0 || hadThinking) {
		a.Content = " " // 上游不接受空的 content
	}
	if keepThinking {
		a.ReasoningContent = historyReasoning(group)
	}
	return a
}

// RestoreThinking 把助手消息里"空文字 + 签名"的思考块补回思考文字（lookup 按签名查回给客户端时省掉的文字，见
// Request.SetThinkingSink），返回补回的和查不到的块数；查不到的不动（这一轮不回放它）。在 BuildRequest 之前调用。
func RestoreThinking(req *MessagesRequest, lookup func(signature string) (string, bool)) (restored, missed int) {
	for i := range req.Messages {
		if req.Messages[i].Role != "assistant" {
			continue
		}
		for j := range req.Messages[i].Content {
			b := &req.Messages[i].Content[j]
			if b.Type != "thinking" || b.Thinking != "" || strings.TrimSpace(b.Signature) == "" {
				continue
			}
			if text, ok := lookup(b.Signature); ok && text != "" {
				b.Thinking = text
				restored++
			} else {
				missed++
			}
		}
	}
	return restored, missed
}

// historyReasoning 取历史里的思考：一组助手消息里恰好一个思考块，且带签名（或是有效的 redacted 内容）时才回放；
// 多个或没签名的不回放（上游只认一个，没签名的验不过）。
func historyReasoning(group []Message) *reasoningContent {
	var found *Block
	for _, m := range group {
		for i := range m.Content {
			if t := m.Content[i].Type; t == "thinking" || t == "redacted_thinking" {
				if found != nil {
					return nil
				}
				found = &m.Content[i]
			}
		}
	}
	if found == nil {
		return nil
	}
	switch found.Type {
	case "thinking":
		if found.Thinking == "" || strings.TrimSpace(found.Signature) == "" {
			return nil
		}
		rc := &reasoningContent{ReasoningText: &struct {
			Text      string `json:"text"`
			Signature string `json:"signature,omitempty"`
		}{Text: found.Thinking, Signature: found.Signature}}
		return rc
	default:
		if raw, err := base64.StdEncoding.DecodeString(found.Data); err != nil || len(raw) == 0 {
			return nil
		}
		return &reasoningContent{RedactedContent: found.Data}
	}
}

// finishedAssistantTurns 数已结束回合里的 assistant 消息：最后一条"开启新回合"的 user 消息（有正文，不只是工具结果）之前的。
func finishedAssistantTurns(msgs []Message) int {
	boundary := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && startsTurn(msgs[i].Content) {
			boundary = i
			break
		}
	}
	n := 0
	for _, m := range msgs[:max(boundary, 0)] {
		if m.Role == "assistant" {
			n++
		}
	}
	return n
}

func startsTurn(c Content) bool {
	for _, b := range c {
		switch b.Type {
		case "tool_result":
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// userContent 转用户消息的内容：文本用换行连起来，图片放进 images，工具结果单独返回。
func (c *converter) userContent(content Content) (string, []kiroImage, []toolResult) {
	var texts []string
	var images []kiroImage
	var results []toolResult
	for _, b := range content {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			if img, note := toKiroImage(b.Source); note != "" {
				texts = append(texts, note)
			} else {
				images = append(images, img)
			}
		case "tool_result":
			if b.ToolUseID == "" {
				continue
			}
			text, imgs := c.toolResultText(b.ResultContent, len(images))
			images = append(images, imgs...)
			status := "success"
			if b.IsError {
				status = "error"
			}
			results = append(results, toolResult{
				ToolUseID: mapToolUseID(b.ToolUseID),
				Content:   []map[string]any{{"text": text}},
				Status:    status,
				IsError:   b.IsError,
			})
		case "tool_use", "thinking", "redacted_thinking":
			// 助手那边的块，不在用户消息里处理
		case "document":
			if b.Title != "" {
				texts = append(texts, fmt.Sprintf("[document %q omitted: documents are not supported by this gateway]", b.Title))
			} else {
				texts = append(texts, "[document omitted: documents are not supported by this gateway]")
			}
			c.dropped = append(c.dropped, "document block")
		default:
			texts = append(texts, fmt.Sprintf("[%s content omitted: not supported by this gateway]", orUnknown(b.Type)))
			c.dropped = append(c.dropped, orUnknown(b.Type)+" block")
		}
	}
	return strings.Join(texts, "\n"), images, results
}

// toolResultText 把工具结果的内容转成文字；里面的图片提到消息的 images（编号接在已有图片后面）。
func (c *converter) toolResultText(raw json.RawMessage, imageBase int) (string, []kiroImage) {
	blocks, err := decodeContent(raw)
	if err != nil {
		return strings.TrimSpace(string(raw)), nil
	}
	var texts []string
	var images []kiroImage
	for _, b := range blocks {
		switch b.Type {
		case "text", "":
			if b.Text != "" {
				texts = append(texts, b.Text)
			}
		case "image":
			if img, note := toKiroImage(b.Source); note != "" {
				texts = append(texts, note)
			} else {
				images = append(images, img)
				texts = append(texts, fmt.Sprintf("[image #%d attached to this message]", imageBase+len(images)))
			}
		default:
			texts = append(texts, fmt.Sprintf("[%s content omitted: not supported by this gateway]", b.Type))
		}
	}
	return strings.Join(texts, "\n"), images
}

// toKiroImage 转 base64 图片；不支持的来源或格式返回一句占位说明。
func toKiroImage(src *Source) (kiroImage, string) {
	var img kiroImage
	if src == nil || src.Type != "base64" || src.Data == "" {
		return img, "[image omitted: only base64 images are supported]"
	}
	format := ""
	switch strings.ToLower(strings.TrimSpace(src.MediaType)) {
	case "image/jpeg", "image/jpg":
		format = "jpeg"
	case "image/png":
		format = "png"
	case "image/gif":
		format = "gif"
	case "image/webp":
		format = "webp"
	default:
		return img, fmt.Sprintf("[image omitted: unsupported image type %q]", src.MediaType)
	}
	img.Format = format
	img.Source.Bytes = src.Data
	return img, ""
}

func orUnknown(t string) string {
	if t == "" {
		return "unknown"
	}
	return t
}

// convertTools 转客户端声明的工具：服务端工具去掉；名字超长的缩短；按小写去重（上游不分大小写）；
// 空描述用名字代替（上游不接受空描述）；描述最长 10000 字；schema 规范化。
func (c *converter) convertTools(tools []Tool) []kiroTool {
	seen := map[string]bool{}
	var out []kiroTool
	for _, t := range tools {
		if t.Type != "" && t.Type != "custom" {
			c.dropped = append(c.dropped, "server tool "+t.Type)
			continue
		}
		name := c.mapToolName(t.Name)
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		desc := t.Description
		if strings.TrimSpace(desc) == "" {
			desc = t.Name
		}
		if utf8.RuneCountInString(desc) > toolDescriptionMax {
			desc = string([]rune(desc)[:toolDescriptionMax])
		}
		var schema any
		_ = json.Unmarshal(t.InputSchema, &schema)
		var kt kiroTool
		kt.ToolSpecification.Name = name
		kt.ToolSpecification.Description = desc
		kt.ToolSpecification.InputSchema.JSON = normalizeSchema(schema)
		out = append(out, kt)
	}
	return out
}

// mapToolName 超过 63 字节的工具名缩短成"前缀_8 位哈希"，并记下映射以便响应里还原。
func (c *converter) mapToolName(name string) string {
	if len(name) <= toolNameMax {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	cut := toolNameMax - 1 - 8
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	short := name[:cut] + "_" + hex.EncodeToString(sum[:])[:8]
	c.toolNames[short] = name
	return short
}

// mapToolUseID 让工具调用 id 符合上游要求（1～64 位 [A-Za-z0-9_-]），不符合的换成确定性的合法 id；
// 调用和结果用同一个映射，配对不受影响。
func mapToolUseID(id string) string {
	ok := id != "" && len(id) <= toolUseIDMax
	for i := 0; ok && i < len(id); i++ {
		ch := id[i]
		ok = ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-'
	}
	if ok {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "toolu_" + hex.EncodeToString(sum[:])[:toolUseIDMax-len("toolu_")]
}

// normalizeSchema 把工具参数 schema 改成上游接受的样子：顶层必须是 object、不带组合关键字，
// properties 是对象、required 是字符串数组、additionalProperties 是布尔或对象；去掉 Draft 2020-12 才有的写法。
func normalizeSchema(v any) any {
	obj, ok := v.(map[string]any)
	if !ok {
		return map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}, "additionalProperties": true}
	}
	delete(obj, "$schema")
	_, hadProps := obj["properties"]
	for _, comb := range []string{"oneOf", "anyOf", "allOf"} {
		variants, _ := obj[comb].([]any)
		delete(obj, comb)
		if hadProps || obj["properties"] != nil {
			continue
		}
		for _, variant := range variants {
			m, _ := variant.(map[string]any)
			if m == nil || m["type"] != "object" {
				continue
			}
			for _, k := range []string{"properties", "required", "additionalProperties", "description"} {
				if val, ok := m[k]; ok {
					if _, exists := obj[k]; !exists {
						obj[k] = val
					}
				}
			}
			break
		}
	}
	obj["type"] = "object"
	props, _ := obj["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
	}
	for k, p := range props {
		props[k] = normalizePropertySchema(p)
	}
	obj["properties"] = props
	var required []any
	if arr, ok := obj["required"].([]any); ok {
		for _, r := range arr {
			if s, ok := r.(string); ok {
				required = append(required, s)
			}
		}
	}
	if required == nil {
		required = []any{}
	}
	obj["required"] = required
	switch obj["additionalProperties"].(type) {
	case bool, map[string]any:
	default:
		obj["additionalProperties"] = true
	}
	return obj
}

func normalizePropertySchema(v any) any {
	obj, ok := v.(map[string]any)
	if !ok {
		return v
	}
	delete(obj, "$schema")
	for _, k := range []string{"exclusiveMinimum", "exclusiveMaximum"} {
		if _, isNum := obj[k].(float64); isNum {
			delete(obj, k)
		}
	}
	for _, k := range []string{"minimum", "maximum"} {
		if f, isNum := obj[k].(float64); isNum && (f > 2147483647 || f < -2147483648) {
			delete(obj, k)
		}
	}
	if props, ok := obj["properties"].(map[string]any); ok {
		for k, p := range props {
			props[k] = normalizePropertySchema(p)
		}
	}
	if items, ok := obj["items"]; ok {
		obj["items"] = normalizePropertySchema(items)
	}
	return obj
}

// filterHistoricalToolResults：历史里每条用户消息只留紧邻的上一条助手消息里有对应调用的工具结果，
// 孤立的、重复的去掉。
func filterHistoricalToolResults(history []historyEntry) {
	for i, h := range history {
		if h.User == nil || h.User.Context == nil || len(h.User.Context.ToolResults) == 0 {
			continue
		}
		pending := map[string]bool{}
		if i > 0 && history[i-1].Assistant != nil {
			for _, u := range history[i-1].Assistant.ToolUses {
				pending[u.ToolUseID] = true
			}
		}
		kept := h.User.Context.ToolResults[:0]
		for _, r := range h.User.Context.ToolResults {
			if pending[r.ToolUseID] {
				delete(pending, r.ToolUseID)
				kept = append(kept, r)
			}
		}
		h.User.Context.ToolResults = kept
		if len(kept) == 0 {
			h.User.Context = nil
		}
	}
}

// validateToolPairing 检查当前消息里的工具结果：只留历史里还没有结果的调用的；
// 返回留下的结果和仍然没有结果的调用 id。
func validateToolPairing(history []historyEntry, results []toolResult) ([]toolResult, map[string]bool) {
	all, answered := map[string]bool{}, map[string]bool{}
	for _, h := range history {
		if h.Assistant != nil {
			for _, u := range h.Assistant.ToolUses {
				all[u.ToolUseID] = true
			}
		}
		if h.User != nil && h.User.Context != nil {
			for _, r := range h.User.Context.ToolResults {
				answered[r.ToolUseID] = true
			}
		}
	}
	unpaired := map[string]bool{}
	for id := range all {
		if !answered[id] {
			unpaired[id] = true
		}
	}
	var kept []toolResult
	for _, r := range results {
		if unpaired[r.ToolUseID] {
			delete(unpaired, r.ToolUseID)
			kept = append(kept, r)
		}
	}
	return kept, unpaired
}

// pairOrphanedToolUses 给没有结果的工具调用补一条"被中断"的结果（上游要求每个调用都有结果）：
// 历史中段的补到紧跟它的用户消息，最后一条助手消息的作为当前消息的结果返回。
func pairOrphanedToolUses(history []historyEntry, orphans map[string]bool) []toolResult {
	if len(orphans) == 0 {
		return nil
	}
	var pending []toolResult
	for _, h := range history {
		switch {
		case h.Assistant != nil:
			for _, u := range h.Assistant.ToolUses {
				if orphans[u.ToolUseID] {
					delete(orphans, u.ToolUseID)
					pending = append(pending, toolResult{
						ToolUseID: u.ToolUseID,
						Content:   []map[string]any{{"text": interruptedToolResult}},
						Status:    "error",
						IsError:   true,
					})
				}
			}
		case h.User != nil && len(pending) > 0:
			if h.User.Context == nil {
				h.User.Context = &inputContext{EnvState: currentEnv()}
			}
			h.User.Context.ToolResults = append(h.User.Context.ToolResults, pending...)
			pending = nil
		}
	}
	return pending
}

// appendPlaceholderTools 给历史里用过、这次没声明的工具补占位定义（名字不分大小写比较）。
func appendPlaceholderTools(tools []kiroTool, history []historyEntry) []kiroTool {
	have := map[string]bool{}
	for _, t := range tools {
		have[strings.ToLower(t.ToolSpecification.Name)] = true
	}
	for _, h := range history {
		if h.Assistant == nil {
			continue
		}
		for _, u := range h.Assistant.ToolUses {
			if have[strings.ToLower(u.Name)] {
				continue
			}
			have[strings.ToLower(u.Name)] = true
			var kt kiroTool
			kt.ToolSpecification.Name = u.Name
			kt.ToolSpecification.Description = placeholderToolDescription
			kt.ToolSpecification.InputSchema.JSON = map[string]any{
				"$schema": "http://json-schema.org/draft-07/schema#", "type": "object",
				"properties": map[string]any{}, "required": []any{}, "additionalProperties": true,
			}
			tools = append(tools, kt)
		}
	}
	return tools
}

// reasoningFields 生成思考强度字段：只对已知接受的模型、且客户端要了思考（或显式给了 effort）时带；
// thinking.type=disabled 时不带，只有 GPT 模型同时给了 effort=none 时带 none（OpenAI 入站的 reasoning_effort=none，
// GPT 不带强度时按默认强度推理）。Opus 4.6 只在 adaptive 下接受。
func reasoningFields(req *MessagesRequest, model string) *additionalFields {
	if !supportsNativeReasoning(model) {
		return nil
	}
	explicit := ""
	if req.OutputConfig != nil {
		explicit = strings.TrimSpace(req.OutputConfig.Effort)
	}
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		if strings.EqualFold(explicit, "none") && usesGPTEffort(model) {
			return &additionalFields{Reasoning: &effortField{Effort: "none"}}
		}
		return nil
	}
	requested := req.Thinking.enabled() || explicit != ""
	if model == "claude-opus-4.6" {
		requested = req.Thinking != nil && req.Thinking.Type == "adaptive"
	}
	if !requested {
		return nil
	}
	effort := explicit
	if effort == "" && req.Thinking != nil && req.Thinking.Type == "enabled" {
		effort = effortFromBudget(req.Thinking.BudgetTokens)
	}
	f := &effortField{Effort: normalizeEffort(model, effort)}
	if usesReasoningField(model) {
		return &additionalFields{Reasoning: f}
	}
	return &additionalFields{OutputConfig: f}
}

// conversationID 取会话 ID：Claude Code 在 metadata.user_id 里带的会话（JSON 的 session_id，或 "…session_<id>"），
// 没有时按系统提示和第一条用户消息派生（同一对话每轮相同）。
func conversationID(req *MessagesRequest, msgs []Message) string {
	if req.Metadata != nil {
		if sid := sessionFromUserID(req.Metadata.UserID); sid != "" {
			return sid
		}
	}
	h := sha256.New()
	h.Write([]byte(req.System.Text()))
	h.Write([]byte{1})
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		for _, b := range m.Content {
			switch {
			case b.Text != "":
				h.Write([]byte(b.Text))
			case b.Source != nil:
				h.Write([]byte(b.Source.Data))
			default:
				h.Write([]byte(b.Type))
			}
			h.Write([]byte{0})
		}
		break
	}
	return derivedUUID("conversation", hex.EncodeToString(h.Sum(nil)))
}

func sessionFromUserID(userID string) string {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return ""
	}
	if strings.HasPrefix(userID, "{") {
		var v struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal([]byte(userID), &v) == nil {
			return strings.TrimSpace(v.SessionID)
		}
		return ""
	}
	if _, sid, ok := strings.Cut(userID, "session_"); ok {
		return strings.TrimSpace(sid)
	}
	return ""
}

// estimateRequestTokens 粗略估算请求的输入 token（上游没报用量时用）：只数文字（正文、工具调用参数、工具结果、
// 工具定义），不数图片。
func estimateRequestTokens(body wireRequest) int {
	var sb strings.Builder
	user := func(u *userInputMessage) {
		sb.WriteString(u.Content)
		if u.Context == nil {
			return
		}
		for _, t := range u.Context.Tools {
			raw, _ := json.Marshal(t)
			sb.Write(raw)
		}
		for _, r := range u.Context.ToolResults {
			for _, c := range r.Content {
				if s, ok := c["text"].(string); ok {
					sb.WriteString(s)
				}
			}
		}
	}
	for _, h := range body.ConversationState.History {
		if h.User != nil {
			user(h.User)
		}
		if a := h.Assistant; a != nil {
			sb.WriteString(a.Content)
			for _, u := range a.ToolUses {
				raw, _ := json.Marshal(u.Input)
				sb.Write(raw)
			}
		}
	}
	user(&body.ConversationState.CurrentMessage.UserInputMessage)
	return estimateTokens(sb.String())
}

// estimateTokens：西文按 4 字符 1 个 token，其它字符每个按 4.5 个西文字符算（经验规则）。
func estimateTokens(s string) int {
	units := 0.0
	for _, r := range s {
		if r < 0x80 {
			units++
		} else {
			units += 4.5
		}
	}
	n := int(units/4 + 0.5)
	if n < 1 && s != "" {
		n = 1
	}
	return n
}

// EstimateTokens 是本地的 token 估算（见 estimateTokens），给提示缓存的模拟按块估算用。
func EstimateTokens(s string) int { return estimateTokens(s) }
