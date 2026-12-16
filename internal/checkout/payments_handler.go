package checkout

import (
	"net/http"
	"strconv"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// errInvalidPaymentID: the payment_id in the path isn't a positive whole
// number.
var errInvalidPaymentID = apperr.Invalid("invalid_payment_id", "payment_id must be a positive whole number")

// maxPaymentBodyBytes bounds POST /payments' body: one hold_id.
const maxPaymentBodyBytes = 1 << 10

// PaymentsHandler serves the payments endpoints. Every route needs a
// logged-in fan.
type PaymentsHandler struct {
	payments *Payments
}

// NewPaymentsHandler returns a payments handler.
func NewPaymentsHandler(payments *Payments) *PaymentsHandler {
	return &PaymentsHandler{payments: payments}
}

// startPaymentRequest is the body of POST /payments.
type startPaymentRequest struct {
	HoldID int64 `json:"hold_id"`
}

// Validate checks the request's shape: a hold.
func (r startPaymentRequest) Validate() error {
	if r.HoldID <= 0 {
		return apperr.InvalidFields(map[string]string{"hold_id": "is required and must be a positive whole number"})
	}
	return nil
}

// StartPayment handles POST /api/v1/payments: 201 with its URL in
// Location when this request created the payment row, whatever the
// payment's status by the time it answers (the webhook may have succeeded
// it before its page was stored: follow-up of build step 4, item 6); 200
// when it found one: the hold's pending payment (a repeat), or, for a hold
// already paid for (converted), the payment that paid for it. The fan is
// then sent to checkout_url.
func (h *PaymentsHandler) StartPayment(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	req, err := httpx.DecodeJSONMax[startPaymentRequest](w, r, maxPaymentBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	payment, created, err := h.payments.StartPayment(r.Context(), userID, req.HoldID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	w.Header().Set("Location", "/api/v1/payments/"+strconv.FormatInt(payment.ID, 10))
	httpx.WriteJSON(w, r, status, newPaymentResponse(payment))
}

// GetPayment handles GET /api/v1/payments/{payment_id}: 200 with the
// payment; 404 for another fan's. The fan's app polls it until the status
// is succeeded, failed or refunded.
func (h *PaymentsHandler) GetPayment(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	paymentID, ok := pathID(r, "payment_id")
	if !ok {
		httpx.WriteError(w, r, errInvalidPaymentID)
		return
	}
	payment, err := h.payments.GetPayment(r.Context(), userID, paymentID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newPaymentResponse(payment))
}

// paymentResponse is a payment as the API shows it (the contract). Our
// reference and the provider's session ID stay inside.
type paymentResponse struct {
	PaymentID   int64      `json:"payment_id"`
	HoldID      int64      `json:"hold_id"`
	Status      string     `json:"status"` // pending, succeeded, failed, refunded
	Amount      int64      `json:"amount"` // cents
	Currency    string     `json:"currency"`
	CheckoutURL *string    `json:"checkout_url"` // null until the provider answered
	ExpiresAt   *time.Time `json:"expires_at"`   // when the checkout session ends
	CreatedAt   time.Time  `json:"created_at"`
	// OrderID is the order the payment became; null when none. succeeded
	// with a null order_id: the money will be refunded (build step 4).
	OrderID *int64 `json:"order_id"`
}

func newPaymentResponse(p Payment) paymentResponse {
	resp := paymentResponse{
		PaymentID: p.ID, HoldID: p.HoldID, Status: p.Status, Amount: p.AmountCents, Currency: p.Currency,
		CheckoutURL: p.CheckoutURL, CreatedAt: p.CreatedAt.UTC(), OrderID: p.OrderID,
	}
	if p.ExpiresAt != nil {
		at := p.ExpiresAt.UTC()
		resp.ExpiresAt = &at
	}
	return resp
}
