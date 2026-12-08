package handlers

import (
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/cristianbutiri/property-manager-v2/internal/database/sqlc"
	"github.com/cristianbutiri/property-manager-v2/internal/services"
)

type ExpenseHandler struct {
	queries *sqlc.Queries
	cityTax *services.CityTaxService
}

func NewExpenseHandler(q *sqlc.Queries, cityTax *services.CityTaxService) *ExpenseHandler {
	return &ExpenseHandler{queries: q, cityTax: cityTax}
}

func (h *ExpenseHandler) verifyPropertyRead(w http.ResponseWriter, r *http.Request, propertyID pgtype.UUID) bool {
	userID, err := getUserID(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if !verifyPropertyRead(r.Context(), h.queries, propertyID, userID) {
		respondError(w, http.StatusNotFound, "property not found")
		return false
	}
	return true
}

func (h *ExpenseHandler) verifyPropertyWrite(w http.ResponseWriter, r *http.Request, propertyID pgtype.UUID) bool {
	userID, err := getUserID(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if !verifyPropertyWrite(r.Context(), h.queries, propertyID, userID) {
		respondError(w, http.StatusNotFound, "property not found")
		return false
	}
	return true
}

func (h *ExpenseHandler) ListByProperty(w http.ResponseWriter, r *http.Request) {
	propertyID, err := getURLParamUUID(r, "id")
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid property id")
		return
	}

	if !h.verifyPropertyRead(w, r, propertyID) {
		return
	}

	startDate, endDate, err := getDateRangeParams(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid date range")
		return
	}

	expenses, err := h.queries.ListExpensesByProperty(r.Context(), sqlc.ListExpensesByPropertyParams{
		PropertyID: propertyID,
		StartDate:  startDate,
		EndDate:    endDate,
	})
	if err != nil {
		respondInternalError(w, "failed to list expenses", err)
		return
	}
	respondJSON(w, http.StatusOK, expenses)
}

type createExpenseRequest struct {
	Category        string   `json:"category"`
	Description     string   `json:"description"`
	Amount          float64  `json:"amount"`
	Currency        string   `json:"currency"`
	Date            string   `json:"date"`
	EndDate         string   `json:"end_date"`
	Recurring       bool     `json:"recurring"`
	IsPercentage    bool     `json:"is_percentage"`
	Percentage      float64  `json:"percentage"`
	IncomePlatforms []string `json:"income_platforms"`
	VatPercentage   float64  `json:"vat_percentage"`
	FixedBasis      string   `json:"fixed_basis"`
}

// allIncomePlatforms is the default income base of a percentage expense.
var allIncomePlatforms = []string{"booking", "airbnb"}

// parseIncomePlatforms reads the platforms a percentage partner payout is computed
// on. Every other expense always counts all income.
func parseIncomePlatforms(selected []string, category string, isPercentage bool) ([]string, error) {
	if category != "partner_payout" || !isPercentage {
		return allIncomePlatforms, nil
	}
	for _, platform := range selected {
		if !slices.Contains(allIncomePlatforms, platform) {
			return nil, fmt.Errorf("unknown income platform %q", platform)
		}
	}
	// Rebuilt from the known list so a repeated platform can't be counted twice.
	platforms := slices.DeleteFunc(slices.Clone(allIncomePlatforms), func(platform string) bool {
		return !slices.Contains(selected, platform)
	})
	if len(platforms) == 0 {
		return nil, fmt.Errorf("select at least one income platform")
	}
	return platforms, nil
}

var cityTaxFixedBases = []string{"guest_night", "night", "booking"}

// parseCityTax reads how a city tax is charged: the VAT a percentage tax leaves
// out of the room price, or what a fixed amount is charged per. Other expenses
// have neither.
func parseCityTax(category string, isPercentage bool, amount, percentage, vatPercentage float64, fixedBasis string) (pgtype.Numeric, pgtype.Text, error) {
	if category != "city_tax" {
		return decimalFromFloat(0), pgtype.Text{}, nil
	}
	if isPercentage {
		if percentage <= 0 || percentage >= 100 {
			return pgtype.Numeric{}, pgtype.Text{}, fmt.Errorf("city tax percentage must be between 0 and 100")
		}
		if vatPercentage < 0 || vatPercentage >= 100 {
			return pgtype.Numeric{}, pgtype.Text{}, fmt.Errorf("VAT percentage must be between 0 and 100")
		}
		return decimalFromFloat(vatPercentage), pgtype.Text{}, nil
	}
	if amount <= 0 {
		return pgtype.Numeric{}, pgtype.Text{}, fmt.Errorf("city tax amount must be positive")
	}
	if !slices.Contains(cityTaxFixedBases, fixedBasis) {
		return pgtype.Numeric{}, pgtype.Text{}, fmt.Errorf("choose what the city tax is charged per")
	}
	return decimalFromFloat(0), pgtype.Text{String: fixedBasis, Valid: true}, nil
}

// recalculateCityTax re-applies a property's city tax to its bookings after a
// city tax expense changed. The expense is saved either way, so a failure is
// only logged.
func (h *ExpenseHandler) recalculateCityTax(r *http.Request, propertyID pgtype.UUID) {
	if err := h.cityTax.Recalculate(r.Context(), propertyID); err != nil {
		log.Printf("ERROR: failed to recalculate city tax: %v", err)
	}
}

// parseEndDate reads the optional last-active day of a recurring expense. An
// empty value means the expense runs indefinitely.
func parseEndDate(s string, start time.Time) (pgtype.Date, error) {
	if s == "" {
		return pgtype.Date{}, nil
	}
	end, err := time.Parse("2006-01-02", s)
	if err != nil {
		return pgtype.Date{}, fmt.Errorf("invalid end date format")
	}
	if end.Before(start) {
		return pgtype.Date{}, fmt.Errorf("end date must be on or after the start date")
	}
	return pgtype.Date{Time: end, Valid: true}, nil
}

func (h *ExpenseHandler) Create(w http.ResponseWriter, r *http.Request) {
	propertyID, err := getURLParamUUID(r, "id")
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid property id")
		return
	}

	if !h.verifyPropertyWrite(w, r, propertyID) {
		return
	}

	var req createExpenseRequest
	if err := decodeJSON(r, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	date, err := time.Parse("2006-01-02", req.Date)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid date format")
		return
	}

	endDate, err := parseEndDate(req.EndDate, date)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.Currency == "" {
		req.Currency = "EUR"
	}

	incomePlatforms, err := parseIncomePlatforms(req.IncomePlatforms, req.Category, req.IsPercentage)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	vatPercentage, fixedBasis, err := parseCityTax(req.Category, req.IsPercentage, req.Amount, req.Percentage, req.VatPercentage, req.FixedBasis)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	expense, err := h.queries.CreateExpense(r.Context(), sqlc.CreateExpenseParams{
		PropertyID:      propertyID,
		Category:        req.Category,
		Description:     req.Description,
		Amount:          decimalFromFloat(req.Amount),
		Currency:        req.Currency,
		Date:            pgtype.Date{Time: date, Valid: true},
		EndDate:         endDate,
		Recurring:       req.Recurring,
		IsPercentage:    req.IsPercentage,
		Percentage:      decimalFromFloat(req.Percentage),
		IncomePlatforms: incomePlatforms,
		VatPercentage:   vatPercentage,
		FixedBasis:      fixedBasis,
	})
	if err != nil {
		respondInternalError(w, "failed to create expense", err)
		return
	}
	if expense.Category == "city_tax" {
		h.recalculateCityTax(r, propertyID)
	}
	respondJSON(w, http.StatusCreated, expense)
}

type updateExpenseRequest struct {
	Category        string   `json:"category"`
	Description     string   `json:"description"`
	Amount          float64  `json:"amount"`
	Currency        string   `json:"currency"`
	Date            string   `json:"date"`
	EndDate         string   `json:"end_date"`
	Recurring       bool     `json:"recurring"`
	IsPercentage    bool     `json:"is_percentage"`
	Percentage      float64  `json:"percentage"`
	IncomePlatforms []string `json:"income_platforms"`
	VatPercentage   float64  `json:"vat_percentage"`
	FixedBasis      string   `json:"fixed_basis"`
}

func (h *ExpenseHandler) Update(w http.ResponseWriter, r *http.Request) {
	userID, err := getUserID(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	id, err := getURLParamUUID(r, "id")
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid expense id")
		return
	}

	expense, err := h.queries.GetExpense(r.Context(), id)
	if err != nil {
		respondError(w, http.StatusNotFound, "expense not found")
		return
	}

	if !verifyPropertyWrite(r.Context(), h.queries, expense.PropertyID, userID) {
		respondError(w, http.StatusNotFound, "expense not found")
		return
	}

	var req updateExpenseRequest
	if err := decodeJSON(r, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	date, err := time.Parse("2006-01-02", req.Date)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid date format")
		return
	}

	endDate, err := parseEndDate(req.EndDate, date)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.Currency == "" {
		req.Currency = "EUR"
	}

	incomePlatforms, err := parseIncomePlatforms(req.IncomePlatforms, req.Category, req.IsPercentage)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	vatPercentage, fixedBasis, err := parseCityTax(req.Category, req.IsPercentage, req.Amount, req.Percentage, req.VatPercentage, req.FixedBasis)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	updated, err := h.queries.UpdateExpense(r.Context(), sqlc.UpdateExpenseParams{
		ID:              id,
		Category:        req.Category,
		Description:     req.Description,
		Amount:          decimalFromFloat(req.Amount),
		Currency:        req.Currency,
		Date:            pgtype.Date{Time: date, Valid: true},
		EndDate:         endDate,
		Recurring:       req.Recurring,
		IsPercentage:    req.IsPercentage,
		Percentage:      decimalFromFloat(req.Percentage),
		IncomePlatforms: incomePlatforms,
		VatPercentage:   vatPercentage,
		FixedBasis:      fixedBasis,
	})
	if err != nil {
		respondError(w, http.StatusNotFound, "expense not found")
		return
	}
	if expense.Category == "city_tax" || updated.Category == "city_tax" {
		h.recalculateCityTax(r, expense.PropertyID)
	}
	respondJSON(w, http.StatusOK, updated)
}

func (h *ExpenseHandler) Delete(w http.ResponseWriter, r *http.Request) {
	userID, err := getUserID(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	id, err := getURLParamUUID(r, "id")
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid expense id")
		return
	}

	expense, err := h.queries.GetExpense(r.Context(), id)
	if err != nil {
		respondError(w, http.StatusNotFound, "expense not found")
		return
	}

	if !verifyPropertyWrite(r.Context(), h.queries, expense.PropertyID, userID) {
		respondError(w, http.StatusNotFound, "expense not found")
		return
	}

	if err := h.queries.DeleteExpense(r.Context(), id); err != nil {
		respondInternalError(w, "failed to delete expense", err)
		return
	}
	if expense.Category == "city_tax" {
		h.recalculateCityTax(r, expense.PropertyID)
	}
	w.WriteHeader(http.StatusNoContent)
}
