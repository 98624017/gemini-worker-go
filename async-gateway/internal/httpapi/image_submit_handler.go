package httpapi

import (
	"net/http"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/validation"
)

type ImageSubmitHandler struct{ *SubmitHandler }

func NewImageSubmitHandler(cfg config.Config, repo submitRepository, taskQueue submitQueue) (*ImageSubmitHandler, error) {
	handler, err := NewSubmitHandler(cfg, repo, taskQueue)
	if err != nil {
		return nil, err
	}
	return &ImageSubmitHandler{handler}, nil
}

func (h *ImageSubmitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	validated, err := validation.ValidateImageGenerationRequest(r)
	if err != nil {
		h.writeValidationError(w, err)
		return
	}
	h.enqueue(w, r, validated.AuthorizationHeader, validated.Model, validated.RequestBodyJSON, domain.RequestProtocolOpenAIImageGeneration)
}
