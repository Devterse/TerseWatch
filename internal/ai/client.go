package ai

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// claudeRequest is everything the raw client needs. UserPrompt MUST already
// be masked; only the analyzer pipeline constructs it.
type claudeRequest struct {
	Model      string
	MaxTokens  int
	UserPrompt string
}

// claudeClient is the raw API client. It is unexported and only held by the
// analyzer, so there is no code path that reaches the network without going
// through budget truncation, masking and the limiter.
type claudeClient interface {
	create(ctx context.Context, req claudeRequest) (modelReply, error)
}

type sdkClient struct {
	c anthropic.Client
}

func newSDKClient(apiKey, baseURL string, hc *http.Client, maxRetries int) *sdkClient {
	opts := []option.RequestOption{
		// Do not let ANTHROPIC_BASE_URL / profiles / other env credentials
		// change where the masked payload goes or which key is used.
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey(apiKey),
		option.WithMaxRetries(maxRetries),
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	if hc != nil {
		opts = append(opts, option.WithHTTPClient(hc))
	}
	return &sdkClient{c: anthropic.NewClient(opts...)}
}

// supportsForcedToolChoice reports whether the model accepts
// tool_choice {type:"tool"}. Claude Opus 5.5, Claude Sonnet 5.5 and the
// Fable/Mythos 5.1+ models reject forced tool choice with a 400, and Fable 5
// cannot disable thinking (which forced tool use requires); for those
// (and unknown future models) we use tool_choice auto + strict tool schema +
// an explicit instruction, and the parser falls back to text if no tool call
// comes back.
func supportsForcedToolChoice(model string) bool {
	m := strings.ToLower(model)
	for _, p := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-fable-5-1", "claude-fable-5-2", "claude-mythos-5-1", "claude-mythos-5-2"} {
		if strings.HasPrefix(m, p) {
			return false
		}
	}
	for _, p := range []string{"claude-3", "claude-haiku-4", "claude-sonnet-4", "claude-opus-4", "claude-haiku-5"} {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return m == "claude-opus-5" || m == "claude-sonnet-5"
}

// buildParams assembles the Messages API request.
//
// Forced path: tool_choice {type:"tool", name:report_root_cause} with
// thinking explicitly disabled (forced tool use is incompatible with
// thinking). Auto path (models that reject forced tool choice): tool_choice
// auto with parallel tool use disabled; thinking is turned off with
// between_tools on Sonnet 5.5, otherwise effort is set to low so thinking
// does not consume the small output budget.
func buildParams(req claudeRequest) anthropic.MessageNewParams {
	props, required := toolSchema()
	tool := anthropic.ToolParam{
		Name:        toolName,
		Description: anthropic.String(toolDescription),
		Strict:      anthropic.Bool(true),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties:  props,
			Required:    required,
			ExtraFields: map[string]any{"additionalProperties": false},
		},
	}
	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(req.Model),
		MaxTokens: int64(req.MaxTokens),
		System:    []anthropic.TextBlockParam{{Text: systemPrompt}},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(req.UserPrompt)),
		},
		Tools: []anthropic.ToolUnionParam{{OfTool: &tool}},
	}
	if supportsForcedToolChoice(req.Model) {
		p.ToolChoice = anthropic.ToolChoiceUnionParam{OfTool: &anthropic.ToolChoiceToolParam{
			Name:                   toolName,
			DisableParallelToolUse: anthropic.Bool(true),
		}}
		p.Thinking = anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}}
		return p
	}
	p.ToolChoice = anthropic.ToolChoiceUnionParam{OfAuto: &anthropic.ToolChoiceAutoParam{
		DisableParallelToolUse: anthropic.Bool(true),
	}}
	if strings.HasPrefix(strings.ToLower(req.Model), "claude-sonnet-5-5") {
		p.Thinking = anthropic.ThinkingConfigParamUnion{OfBetweenTools: &anthropic.ThinkingConfigBetweenToolsParam{}}
	} else {
		p.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortLow}
	}
	return p
}

func (s *sdkClient) create(ctx context.Context, req claudeRequest) (modelReply, error) {
	msg, err := s.c.Messages.New(ctx, buildParams(req))
	if err != nil {
		return modelReply{}, fmt.Errorf("ai: claude messages call: %w", err)
	}
	r := modelReply{StopReason: string(msg.StopReason), InputTokens: msg.Usage.InputTokens, OutputTokens: msg.Usage.OutputTokens}
	var text []string
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case anthropic.ToolUseBlock:
			if b.Name == toolName && r.ToolInput == nil {
				r.ToolInput = b.Input
			}
		case anthropic.TextBlock:
			if t := strings.TrimSpace(b.Text); t != "" {
				text = append(text, t)
			}
		}
	}
	r.Text = strings.Join(text, "\n")
	return r, nil
}
