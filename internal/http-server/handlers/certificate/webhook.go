package certificate

import (
	"errors"
	"log/slog"
	"net/http"
	"zohoclient/entity"
	"zohoclient/internal/lib/api/request"
	"zohoclient/internal/lib/api/response"
	apierrors "zohoclient/internal/lib/errors"

	"github.com/go-chi/render"
)

// Core takes a certificate status a manager set in Zoho.
type Core interface {
	UpdateCertificateStatus(update *entity.CertificateStatusUpdate) error
}

// Webhook receives certificate status changes from a Zoho workflow on Contacts. The body is the
// usual envelope, {"data": {...}} or {"data": [{...}]}; see docs/apiv1.md.
func Webhook(logger *slog.Logger, core Core) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		log := logger.With(
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("remote_addr", r.RemoteAddr),
			slog.String("op", "handlers.certificate.Webhook"),
		)
		fail := func(apiErr *apierrors.APIError, msg string, err error, body []byte) {
			l := log.With(slog.String("error_code", string(apiErr.Code)), slog.String("payload", request.Snippet(body)))
			if err != nil {
				l = l.With(slog.String("error", err.Error()))
			}
			if apiErr.HTTPStatus >= 500 {
				l.Error(msg)
			} else {
				l.Warn(msg)
			}
			w.WriteHeader(apiErr.HTTPStatus)
			render.JSON(w, r, response.ErrorFromAPIError(apiErr))
		}

		req, body, err := request.DecodeWithBody(r)
		if err != nil {
			if errors.Is(err, request.ErrEmptyBody) {
				fail(apierrors.NewBadRequestError("Empty request body"), "request body is empty", nil, body)
				return
			}
			fail(apierrors.NewBadRequestError("Invalid request format"), "failed to decode request", err, body)
			return
		}

		var updates []entity.CertificateStatusUpdate
		if err = request.DecodeAndValidateArrayData(req, r, &updates); err != nil {
			fail(apierrors.NewValidationError("Invalid certificate data"), "failed to decode certificate data", err, body)
			return
		}

		for i := range updates {
			err = core.UpdateCertificateStatus(&updates[i])
			if errors.Is(err, entity.ErrUnknownCertificateStatus) {
				fail(apierrors.NewValidationError(err.Error()), "unknown certificate status", err, body)
				return
			}
			if err != nil {
				fail(apierrors.NewInternalError("certificate status not queued"), "certificate status not queued", err, body)
				return
			}
		}

		render.JSON(w, r, response.OkWithMessage("certificate status queued", "success"))
	}
}
