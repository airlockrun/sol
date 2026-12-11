package provider

import (
	"context"
	"errors"
	"strings"

	"github.com/airlockrun/goai/message"
)

// PrepareMediaMessages projects media for one selected model without changing
// canonical history. Newest supported media wins the request's encoded-byte and
// count budgets. Omitted media remains a truthful text item in its original role
// and tool result; call identities and outcomes are never changed.
func PrepareMediaMessages(ctx context.Context, messages []message.Message, validator ModelValidator, maxBytes, maxCount int) ([]message.Message, error) {
	if maxBytes <= 0 || maxCount <= 0 {
		return nil, errors.New("media projection requires positive byte and count limits")
	}
	out := append([]message.Message(nil), messages...)
	bytesLeft, countLeft := maxBytes, maxCount
	admit := func(role message.Role, file message.FilePart, nested bool) string {
		kind := "file"
		if strings.HasPrefix(file.MimeType, "image/") {
			kind = "image"
		}
		unsupported := "[" + kind + " not supplied to this model: the selected model or adapter does not support this media representation.]"
		if validator.ValidateFile(role, file) != nil {
			return unsupported
		}
		probe := message.Message{Role: role, Content: message.Content{Parts: []message.Part{file}}}
		if nested {
			// Validate actual tool-result placement, not user-attachment support.
			item := message.ToolContentItem{Type: "file-data", MediaType: file.MimeType}
			switch data := file.Data.(type) {
			case message.FileDataBytes:
				item.Data = data.Data
			case message.FileDataURL:
				item.Type, item.URL = "file-url", data.URL
			default:
				return unsupported
			}
			probe = message.NewToolMessage("media-admission", "media", message.ContentOutput{Value: []message.ToolContentItem{item}})
		}
		if validator.ValidateMessages([]message.Message{probe}) != nil {
			return unsupported
		}
		size := 0
		switch data := file.Data.(type) {
		case message.FileDataBytes:
			size = len(data.Data)
		case message.FileDataText:
			size = len(data.Text)
		case message.FileDataURL:
			size = len(data.URL)
		}
		if countLeft == 0 || size > bytesLeft {
			return "[" + kind + " not supplied to this model: cumulative media byte/count limit; newer media takes priority.]"
		}
		bytesLeft -= size
		countLeft--
		return ""
	}
	for mi := len(out) - 1; mi >= 0; mi-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out[mi].Content.Parts = append([]message.Part(nil), out[mi].Content.Parts...)
		for pi := len(out[mi].Content.Parts) - 1; pi >= 0; pi-- {
			switch p := out[mi].Content.Parts[pi].(type) {
			case message.FilePart:
				if reason := admit(out[mi].Role, p, false); reason != "" {
					out[mi].Content.Parts[pi] = message.TextPart{Text: reason}
				}
			case message.ToolResultPart:
				content, ok := p.Output.(message.ContentOutput)
				if !ok {
					continue
				}
				content.Value = append([]message.ToolContentItem(nil), content.Value...)
				for ci := len(content.Value) - 1; ci >= 0; ci-- {
					item := content.Value[ci]
					if item.Type == "text" {
						continue
					}
					parts, err := message.ToolContentParts(message.ContentOutput{Value: []message.ToolContentItem{item}})
					if err != nil {
						return nil, err
					}
					for _, part := range parts {
						if file, ok := part.(message.FilePart); ok {
							if reason := admit(message.RoleTool, file, true); reason != "" {
								content.Value[ci] = message.ToolContentItem{Type: "text", Text: reason}
							}
						}
					}
				}
				p.Output = content
				out[mi].Content.Parts[pi] = p
			}
		}
	}
	return out, nil
}
