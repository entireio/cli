package redact

import "strings"

// ScreenJSONObject checks an entire decoded JSON object before transmission.
// Callers must decode strictly (including rejecting duplicate keys). Unlike
// transcript redaction, no field, image or key is exempt. Reject rather than
// rewriting the payload, including on scanner degradation or any occurrence
// of the caller's known credential. Only in-process detectors run.
func ScreenJSONObject(obj map[string]any, credential string) bool {
	return obj != nil && credential != "" && screenValue(obj, "", false, credential) && !scannerDegradedSole()
}

func screenValue(value any, key string, credentialContext bool, credential string) bool {
	switch v := value.(type) {
	case map[string]any:
		credentialContext = credentialContext || isCredentialJSONObject(v)
		for k, child := range v {
			if strings.Contains(k, credential) || String(k) != k || !screenValue(child, k, credentialContext, credential) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !screenValue(child, key, credentialContext, credential) {
				return false
			}
		}
	case string:
		return !strings.Contains(v, credential) && redactLeafValue(key, credentialContext, v, regexLayers) == v
	case nil, bool, float64:
		return true
	default:
		return false
	}
	return true
}
