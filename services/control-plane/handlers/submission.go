package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/lob-bench/control-plane/apierrors"
	"github.com/lob-bench/control-plane/middleware"
	"github.com/lob-bench/control-plane/repository"
	"github.com/lob-bench/control-plane/security"
)

var validLanguages = map[string]bool{"cpp": true, "rust": true, "go": true, "python": true}

func allowedExt(language, filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == ".zip" {
		return true
	}
	return language == "cpp" && ext == ".cpp"
}

type buildJob struct {
	SubmissionID string `json:"submission_id"`
	ContestantID string `json:"contestant_id"`
	Language     string `json:"language"`
}

// CreateSubmission handles POST /v1/submissions, storing the validated artifact
// directly into TimescaleDB BYTEA and queueing a BuildJob on Kafka.
func (h *Handlers) CreateSubmission(w http.ResponseWriter, r *http.Request) {
	contestant, ok := middleware.ContestantFromContext(r.Context())
	if !ok {
		apierrors.WriteError(w, &apierrors.ErrUnauthorized{Message: "no contestant in context"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.d.MaxUploadBytes+1024*1024)
	if err := r.ParseMultipartForm(h.d.MaxUploadBytes); err != nil {
		apierrors.WriteError(w, &apierrors.ErrValidation{Field: "file", Message: "could not parse multipart form"})
		return
	}

	language := strings.ToLower(r.FormValue("language"))
	if !validLanguages[language] {
		apierrors.WriteError(w, &apierrors.ErrValidation{Field: "language", Message: "language must be one of cpp, rust, go, python"})
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		apierrors.WriteError(w, &apierrors.ErrValidation{Field: "file", Message: "file field is required"})
		return
	}
	defer file.Close()

	if err := security.ValidateFilename(header.Filename); err != nil {
		apierrors.WriteError(w, err)
		return
	}
	if !allowedExt(language, header.Filename) {
		apierrors.WriteError(w, &apierrors.ErrValidation{Field: "file", Message: "file extension does not match language"})
		return
	}
	if header.Size > h.d.MaxUploadBytes {
		apierrors.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "File too large"})
		return
	}

	data, err := io.ReadAll(io.LimitReader(file, h.d.MaxUploadBytes+1))
	if err != nil {
		apierrors.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read upload"})
		return
	}
	if int64(len(data)) > h.d.MaxUploadBytes {
		apierrors.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "File too large"})
		return
	}
	if len(data) == 0 {
		apierrors.WriteError(w, &apierrors.ErrValidation{Field: "file", Message: "file is empty"})
		return
	}

	filename := filepath.Base(header.Filename)
	if strings.HasSuffix(strings.ToLower(filename), ".zip") {
		if err := security.ValidateZipBytes(data); err != nil {
			apierrors.WriteError(w, err)
			return
		}
	}

	subID := "sub_" + uuid.Must(uuid.NewV7()).String()
	sub := &repository.Submission{
		ID:             subID,
		ContestantID:   contestant.ID,
		ContestantName: contestant.Name,
		Language:       language,
		Filename:       filename,
		ArtifactBytes:  data,
		Status:         "pending",
	}
	if err := h.d.Submissions.Create(r.Context(), sub); err != nil {
		h.d.Logger.Error("submission insert failed", "error", err)
		apierrors.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not persist submission"})
		return
	}

	job := buildJob{SubmissionID: subID, ContestantID: contestant.ID, Language: language}
	if b, err := json.Marshal(job); err == nil && h.d.Producer != nil {
		if err := h.d.Producer.Produce(r.Context(), h.d.BuildJobsTopic, []byte(subID), b); err != nil {
			h.d.Logger.Error("kafka publish failed", "submission_id", subID, "error", err)
			_ = h.d.Submissions.UpdateStatus(r.Context(), subID, "failed", "enqueue failed: "+err.Error())
			apierrors.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "failed to enqueue build job"})
			return
		}
	}

	apierrors.WriteJSON(w, http.StatusAccepted, map[string]string{
		"submission_id": subID,
		"status":        "pending",
		"message":       "Build queued",
	})
}

// GetSubmission handles GET /v1/submissions/{id}, returning 404 for other contestants.
func (h *Handlers) GetSubmission(w http.ResponseWriter, r *http.Request) {
	contestant, _ := middleware.ContestantFromContext(r.Context())
	id := chi.URLParam(r, "id")
	sub, err := h.d.Submissions.GetByID(r.Context(), id)
	if err != nil {
		apierrors.WriteError(w, err)
		return
	}
	if contestant == nil || sub.ContestantID != contestant.ID {
		apierrors.WriteError(w, &apierrors.ErrNotFound{Message: "submission not found"})
		return
	}
	apierrors.WriteJSON(w, http.StatusOK, sub)
}

// GetSubmissionLogs handles GET /v1/submissions/{id}/logs.
func (h *Handlers) GetSubmissionLogs(w http.ResponseWriter, r *http.Request) {
	contestant, _ := middleware.ContestantFromContext(r.Context())
	id := chi.URLParam(r, "id")
	sub, err := h.d.Submissions.GetByID(r.Context(), id)
	if err != nil {
		apierrors.WriteError(w, err)
		return
	}
	if contestant == nil || sub.ContestantID != contestant.ID {
		apierrors.WriteError(w, &apierrors.ErrNotFound{Message: "submission not found"})
		return
	}
	logs := ""
	if sub.ErrorLog != nil {
		logs = *sub.ErrorLog
	}
	apierrors.WriteJSON(w, http.StatusOK, map[string]string{"logs": logs})
}
