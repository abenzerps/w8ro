package gateway

import "github.com/abenzerps/w8ro/internal/app"

type chatContentRejection struct {
	code     GatewayDecodeLocalCode
	reason   app.ExecutionObservationReason
	partType string
}

func (rejection *chatContentRejection) record(first chatContentRejection) {
	if rejection.code == "" {
		*rejection = first
	}
}

type chatContentPart struct {
	text  string
	image app.ExecutionImage
}

func parseChatContentPart(raw any, allowImage bool, tally *gatewayClassificationTally) (chatContentPart, chatContentRejection, bool) {
	object, ok := raw.(map[string]any)
	if !ok {
		return chatContentPart{}, chatContentRejection{}, false
	}
	partType, ok := object["type"].(string)
	if !ok {
		return chatContentPart{}, chatContentRejection{}, false
	}
	for key := range object {
		if partType == "image_url" && key == "image_url" {
			continue
		}
		rule, known := chatContentPartRules[key]
		if !known {
			tally.recordIgnored(app.ExecutionObservationIgnoredOther)
		} else if rule.class == fieldIgnore {
			tally.recordIgnored(rule.ignored)
		}
	}
	switch partType {
	case "text":
		value, ok := object["text"].(string)
		if ok && value == "" {
			tally.recordMapped(app.ExecutionObservationMappedEmptyText)
		}
		return chatContentPart{text: value}, chatContentRejection{}, ok
	case "image_url":
		if !allowImage {
			return chatContentPart{}, chatContentRejection{
				code: LocalCodeInvalidRequest, reason: app.ExecutionObservationReasonImageRoleUnsupported,
			}, true
		}
		if image, ok := parseChatImage(object["image_url"], tally); ok {
			return chatContentPart{image: image}, chatContentRejection{}, true
		}
		return chatContentPart{}, chatContentRejection{
			code: LocalCodeInvalidImage, reason: app.ExecutionObservationReasonInvalidImage,
		}, true
	default:
		return chatContentPart{}, chatContentRejection{
			code: LocalCodeUnsupportedContent, reason: app.ExecutionObservationReasonUnsupportedContent,
			partType: safeChatContentType(partType),
		}, true
	}
}

func parseChatImage(raw any, tally *gatewayClassificationTally) (app.ExecutionImage, bool) {
	var address string
	switch value := raw.(type) {
	case string:
		address = value
	case map[string]any:
		for key := range value {
			if key != "url" && key != "detail" {
				tally.recordIgnored(app.ExecutionObservationIgnoredOther)
			}
		}
		if detail, present := value["detail"]; present {
			switch detail.(type) {
			case nil:
				tally.recordIgnored(app.ExecutionObservationIgnoredNullOptional)
			case string:
			default:
				return app.ExecutionImage{}, false
			}
		}
		var ok bool
		address, ok = value["url"].(string)
		if !ok {
			return app.ExecutionImage{}, false
		}
	default:
		return app.ExecutionImage{}, false
	}
	image, err := app.ParseExecutionImage(address)
	return image, err == nil
}

func safeChatContentType(value string) string {
	if len(value) == 0 || len(value) > 64 {
		return "unknown"
	}
	for index := range len(value) {
		if value[index] < 0x21 || value[index] > 0x7e {
			return "unknown"
		}
	}
	return value
}
