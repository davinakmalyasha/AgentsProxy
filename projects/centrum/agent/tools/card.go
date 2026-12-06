package centrumbadminton

import "encoding/json"

// cardSuffix renders the structured-result marker the dashboard chat
// turns into a result card (same pattern as the XLSX: marker): the tool
// result carries one `CARD:{json}` line, agent.md instructs the model
// to copy it verbatim at the end of its reply, and the frontend parses
// it back out. The text before the marker stays the model-readable
// result; the marker is system-to-UI, never user prose.
func cardSuffix(kind, title, subtitle string, lines ...string) string {
	payload, err := json.Marshal(map[string]any{
		"type":     kind,
		"title":    title,
		"subtitle": subtitle,
		"lines":    lines,
	})
	if err != nil {
		return ""
	}
	return "\nCARD:" + string(payload)
}
