package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"

	"supabase-manager/internal/contracts"
)

const (
	zipLimit     = "FUNCTION_ZIP_TOO_LARGE"
	moduleLimit  = "FUNCTION_TOO_MANY_MODULES"
	sourceLimit  = "FUNCTION_SOURCE_TOO_LARGE"
	projectLimit = "PROJECT_FUNCTIONS_TOO_LARGE"
)

// Only these local archive diagnostics may be surfaced during an authorized
// review. Never return raw ZIP parser errors or untrusted paths to the browser.
type functionUploadError interface {
	error
	write(http.ResponseWriter)
}

type functionArchiveError struct {
	code, message string
}

func (e *functionArchiveError) Error() string { return e.message }

func (e *functionArchiveError) write(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, e.code, e.message)
}

var printableZipEntry = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_. /-]{0,79}$`)

func zipEntryLabel(index int, name string) string {
	if printableZipEntry.MatchString(name) {
		return strconv.Quote(name)
	}
	return fmt.Sprintf("at ZIP entry %d", index+1)
}

type functionLimitError struct {
	code   string
	actual uint64
	limit  int
}

func (e *functionLimitError) Error() string {
	subject := "The function ZIP"
	switch e.code {
	case moduleLimit:
		return fmt.Sprintf("The function ZIP contains %d helper modules. The limit is %d helper modules, excluding index.ts.", e.actual, e.limit)
	case sourceLimit:
		subject = "The uncompressed source for this function (including module names and separators)"
	case projectLimit:
		subject = "The combined source for all active functions after this change"
	}
	return fmt.Sprintf("%s is %d bytes. The limit is %d KiB (%d bytes).", subject, e.actual, e.limit/1024, e.limit)
}

func (e *functionLimitError) write(w http.ResponseWriter) {
	actual, limit := "actualBytes", "limitBytes"
	if e.code == moduleLimit {
		actual, limit = "actualModules", "limitModules"
	}
	writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]any{
		"code": e.code, "message": e.Error(),
		"fields": map[string]string{actual: strconv.FormatUint(e.actual, 10), limit: strconv.Itoa(e.limit)},
	}})
}

// Only the Worker can count the proposed active set, including replacements
// and archived restores. A rejection is never parsed as an approval.
func projectSizeRejection(raw []byte, req changeIntent, revision int) *functionLimitError {
	if req.Action != "plan" || (req.Kind != "deploy" && req.Kind != "restore" && req.Kind != "rollback") {
		return nil
	}
	var out struct {
		Binding  inventoryBinding `json:"binding"`
		Head     string           `json:"head"`
		Action   string           `json:"action"`
		Kind     string           `json:"kind"`
		Name     string           `json:"name"`
		Revision int              `json:"revision"`
		Actual   uint64           `json:"projectBytes"`
		Limit    int              `json:"limitBytes"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&out) != nil || d.Decode(new(any)) != io.EOF || out.Binding != req.Binding ||
		out.Head != req.Head || out.Action != req.Action || out.Kind != req.Kind ||
		out.Name != req.Name || out.Revision != revision || out.Limit != contracts.MaxWorkerProjectBytes ||
		out.Actual <= contracts.MaxWorkerProjectBytes || out.Actual > 8*contracts.MaxWorkerFunctionBytes {
		return nil
	}
	return &functionLimitError{projectLimit, out.Actual, out.Limit}
}
