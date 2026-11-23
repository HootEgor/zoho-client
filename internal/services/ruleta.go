package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/lib/sl"
)

// Errors POST /v1/orders/{order_id}/register answers with (contract v2, Td19796aa).
var (
	// ErrRuletaOrderNotFound is 404: ruleta cannot see the order in the shop database.
	ErrRuletaOrderNotFound = errors.New("ruleta: order not found")
	// ErrRuletaPaymentCodeUnmapped is 422: the order's payment_code maps to no payment method.
	ErrRuletaPaymentCodeUnmapped = errors.New("ruleta: payment_code not mapped to a payment method")
	// ErrRuletaNoRegister is 503: no current register serves the order's payment method.
	ErrRuletaNoRegister = errors.New("ruleta: no cash register available")
)

// Ruleta is the client of the ruleta cash-register service, limited to the sync role: it pins a
// register to an order and never sees payment credentials.
type Ruleta struct {
	baseURL string
	token   string
	client  *http.Client
	log     *slog.Logger
}

// NewRuleta returns a client for the ruleta API rooted at baseURL.
func NewRuleta(baseURL, token string, log *slog.Logger) (*Ruleta, error) {
	if baseURL == "" {
		return nil, fmt.Errorf("ruleta url is empty")
	}
	if token == "" {
		return nil, fmt.Errorf("ruleta token is empty")
	}
	return &Ruleta{
		baseURL: baseURL,
		token:   token,
		client:  &http.Client{Timeout: 10 * time.Second},
		log:     log.With(sl.Module("ruleta")),
	}, nil
}

// AssignRegister pins the register for the order's payment method to the order, or returns the one
// already pinned. Idempotent on ruleta's side.
func (r *Ruleta) AssignRegister(orderID int64) (*entity.RegisterAssignment, error) {
	fullURL, err := buildURL(r.baseURL, "v1", "orders", strconv.FormatInt(orderID, 10), "register")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, fullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+r.token)

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ruleta: send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("ruleta: read response: %w", err)
	}

	var envelope struct {
		Data          *entity.RegisterAssignment `json:"data"`
		Success       bool                       `json:"success"`
		StatusMessage string                     `json:"status_message"`
	}
	// An error body that is not the envelope (a proxy page) still classifies by status.
	_ = json.Unmarshal(body, &envelope)

	if resp.StatusCode != http.StatusOK {
		msg := envelope.StatusMessage
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		var sentinel error
		switch resp.StatusCode {
		case http.StatusNotFound:
			sentinel = ErrRuletaOrderNotFound
		case http.StatusUnprocessableEntity:
			sentinel = ErrRuletaPaymentCodeUnmapped
		case http.StatusServiceUnavailable:
			sentinel = ErrRuletaNoRegister
		default:
			return nil, fmt.Errorf("ruleta: %d %s: %s", resp.StatusCode, http.StatusText(resp.StatusCode), msg)
		}
		return nil, fmt.Errorf("%w: %s", sentinel, msg)
	}

	if !envelope.Success || envelope.Data == nil {
		return nil, fmt.Errorf("ruleta: unexpected response: %s", strings.TrimSpace(string(body)))
	}
	if envelope.Data.RegisterID == "" {
		return nil, fmt.Errorf("ruleta: response without register_id")
	}
	return envelope.Data, nil
}
