// Package http — /v1/holds, /v1/hold-groups (HW1, V3), /v1/orders.
package http

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/nikolaysavelev/soldout/internal/booking/api"
	catalogapi "github.com/nikolaysavelev/soldout/internal/catalog/api"
	"github.com/nikolaysavelev/soldout/internal/platform/httpx"
	"github.com/nikolaysavelev/soldout/internal/platform/otel"
)

// Handler — хендлеры бронирования.
type Handler struct{ svc api.Service }

// New создаёт хендлеры.
func New(svc api.Service) *Handler { return &Handler{svc: svc} }

// Mount регистрирует маршруты.
func (h *Handler) Mount(r chi.Router) {
	r.Post("/v1/holds", h.createHold)
	r.Get("/v1/holds/{id}", h.getHold)
	r.Delete("/v1/holds/{id}", h.releaseHold)
	r.Post("/v1/hold-groups", h.createGroup)
	r.Get("/v1/hold-groups/{id}", h.getGroup)
	r.Delete("/v1/hold-groups/{id}", h.releaseGroup)
	r.Post("/v1/orders", h.createOrder)
	r.Get("/v1/orders/{id}", h.getOrder)
	r.Post("/v1/orders/{id}/pay", h.payOrder)
}

type holdRequest struct {
	EventID uuid.UUID `json:"event_id"`
	SeatID  int64     `json:"seat_id"`
	UserID  uuid.UUID `json:"user_id"`
}

func (h *Handler) createHold(w http.ResponseWriter, r *http.Request) {
	var in holdRequest
	if err := httpx.Decode(r, &in); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	otel.SetUser(r.Context(), in.UserID.String())
	hold, err := h.svc.CreateHold(r.Context(), api.CreateHoldInput{
		EventID: in.EventID, SeatID: in.SeatID, UserID: in.UserID, AdmissionToken: r.Header.Get("X-Admission-Token"),
	})
	if err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	httpx.JSON(w, http.StatusCreated, hold)
}

func (h *Handler) getHold(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	hold, err := h.svc.GetHold(r.Context(), id)
	if err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	httpx.JSON(w, http.StatusOK, hold)
}

func (h *Handler) releaseHold(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := h.svc.ReleaseHold(r.Context(), id); err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type groupRequest struct {
	EventID  uuid.UUID `json:"event_id"`
	SectorID uuid.UUID `json:"sector_id"`
	UserID   uuid.UUID `json:"user_id"`
	N        int       `json:"n"`
	Row      int       `json:"row"` // 0 или нет поля — любой ряд
}

// createGroup — POST /v1/hold-groups: 201 новая группа, 200 повтор с тем же Idempotency-Key.
func (h *Handler) createGroup(w http.ResponseWriter, r *http.Request) {
	var in groupRequest
	if err := httpx.Decode(r, &in); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	otel.SetUser(r.Context(), in.UserID.String())
	group, created, err := h.svc.CreateGroupHold(r.Context(), api.CreateGroupInput{
		EventID: in.EventID, SectorID: in.SectorID, UserID: in.UserID, N: in.N, Row: in.Row,
		AdmissionToken: r.Header.Get("X-Admission-Token"), IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	httpx.JSON(w, status, group)
}

func (h *Handler) getGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	group, err := h.svc.GetGroup(r.Context(), id)
	if err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	httpx.JSON(w, http.StatusOK, group)
}

func (h *Handler) releaseGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := h.svc.ReleaseGroup(r.Context(), id); err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type orderRequest struct {
	HoldIDs []uuid.UUID `json:"hold_ids"`
	UserID  uuid.UUID   `json:"user_id"`
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	var in orderRequest
	if err := httpx.Decode(r, &in); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	otel.SetUser(r.Context(), in.UserID.String())
	order, created, err := h.svc.CreateOrder(r.Context(), api.CreateOrderInput{
		HoldIDs: in.HoldIDs, UserID: in.UserID, IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	httpx.JSON(w, status, order)
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	order, err := h.svc.GetOrder(r.Context(), id)
	if err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	httpx.JSON(w, http.StatusOK, order)
}

func (h *Handler) payOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	order, err := h.svc.PayOrder(r.Context(), api.PayOrderInput{OrderID: id, IdempotencyKey: r.Header.Get("Idempotency-Key")})
	if err != nil {
		httpx.WriteError(w, r, mapErr(err))
		return
	}
	httpx.JSON(w, http.StatusOK, order)
}

func parseID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, r, httpx.NewError(http.StatusBadRequest, "bad_request", "id должен быть UUID"))
		return uuid.Nil, false
	}
	return id, true
}

func mapErr(err error) error {
	switch {
	case errors.Is(err, api.ErrSeatHeld):
		return httpx.Wrap(http.StatusConflict, "seat_held", err)
	case errors.Is(err, api.ErrSeatSold):
		return httpx.Wrap(http.StatusConflict, "seat_sold", err)
	case errors.Is(err, api.ErrHoldLimit):
		return httpx.Wrap(http.StatusUnprocessableEntity, "hold_limit", err)
	case errors.Is(err, api.ErrSalesClosed):
		return httpx.Wrap(http.StatusConflict, "sales_closed", err)
	case errors.Is(err, api.ErrSeatNotInEvent):
		return httpx.Wrap(http.StatusUnprocessableEntity, "seat_not_in_event", err)
	case errors.Is(err, api.ErrAdmissionRequired):
		return httpx.Wrap(http.StatusUnauthorized, "admission_required", err)
	case errors.Is(err, api.ErrHoldNotFound), errors.Is(err, api.ErrOrderNotFound), errors.Is(err, api.ErrGroupNotFound):
		return httpx.Wrap(http.StatusNotFound, "not_found", err)
	case errors.Is(err, catalogapi.ErrEventNotFound), errors.Is(err, catalogapi.ErrSeatNotFound), errors.Is(err, catalogapi.ErrSectorNotFound):
		return httpx.Wrap(http.StatusNotFound, "not_found", err)
	// V3 «Друзья рядом»
	case errors.Is(err, api.ErrNoAdjacentSeats):
		return httpx.Wrap(http.StatusConflict, "no_adjacent_seats", err)
	case errors.Is(err, api.ErrSeatsContended):
		return httpx.Wrap(http.StatusConflict, "seats_contended", err)
	case errors.Is(err, api.ErrGroupPartial):
		return httpx.Wrap(http.StatusUnprocessableEntity, "group_partial", err)
	case errors.Is(err, api.ErrSectorNotSeated):
		return httpx.Wrap(http.StatusUnprocessableEntity, "sector_not_seated", err)
	case errors.Is(err, api.ErrHoldNotActive), errors.Is(err, api.ErrHoldExpired), errors.Is(err, api.ErrHoldAlreadyOrdered):
		return httpx.Wrap(http.StatusConflict, "hold_state", err)
	case errors.Is(err, api.ErrOrderExpired):
		return httpx.Wrap(http.StatusConflict, "order_expired", err)
	case errors.Is(err, api.ErrOrderNotPending):
		return httpx.Wrap(http.StatusConflict, "order_state", err)
	case errors.Is(err, api.ErrPaymentFailed):
		return httpx.Wrap(http.StatusPaymentRequired, "payment_failed", err)
	case errors.Is(err, api.ErrIdempotencyConflict):
		return httpx.Wrap(http.StatusConflict, "idempotency_conflict", err)
	case errors.Is(err, api.ErrHoldsMismatch), errors.Is(err, api.ErrValidation):
		return httpx.Wrap(http.StatusUnprocessableEntity, "validation", err)
	}
	return err
}
