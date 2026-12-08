package services

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/cristianbutiri/property-manager-v2/internal/database/sqlc"
)

// CityTaxService works out the city tax on Booking.com bookings from the
// property's city tax expenses. Booking.com collects the tax from the guest and
// passes it on in the payout, so a booking's gross and net include it, while the
// dashboard charges it as an expense: it stays in the income partner payouts are
// computed on, but not in profit.
type CityTaxService struct {
	queries     *sqlc.Queries
	exchangeSvc *ExchangeService
}

func NewCityTaxService(q *sqlc.Queries, exchangeSvc *ExchangeService) *CityTaxService {
	return &CityTaxService{queries: q, exchangeSvc: exchangeSvc}
}

// CityTaxRules are a property's city tax expenses, oldest first.
type CityTaxRules []sqlc.Expense

func (s *CityTaxService) Rules(ctx context.Context, propertyID pgtype.UUID) (CityTaxRules, error) {
	return s.queries.ListCityTaxExpensesByProperty(ctx, propertyID)
}

// Active is the rule covering a booking that checks out on checkOut, the one
// starting last when several overlap. Like other expenses, a recurring rule runs
// from its date through its end date and a one-off rule covers its month.
func (r CityTaxRules) Active(checkOut time.Time) *sqlc.Expense {
	var active *sqlc.Expense
	for i := range r {
		rule := &r[i]
		start := rule.Date.Time
		var end time.Time // exclusive; zero means open-ended
		if rule.Recurring {
			if rule.EndDate.Valid {
				end = rule.EndDate.Time.AddDate(0, 0, 1)
			}
		} else {
			start = time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, start.Location())
			end = start.AddDate(0, 1, 0)
		}
		if checkOut.Before(start) || (!end.IsZero() && !checkOut.Before(end)) {
			continue
		}
		active = rule
	}
	return active
}

// BookingStay is what a city tax is charged on.
type BookingStay struct {
	Nights   int
	Guests   int // 0 when unknown, counted as one guest
	Currency string
	CheckOut time.Time
}

var hundred = decimal.NewFromInt(100)

// Tax is the city tax a rule charges on a booking's room price, in the
// booking's currency. No rule charges nothing.
func (s *CityTaxService) Tax(ctx context.Context, rule *sqlc.Expense, roomPrice decimal.Decimal, stay BookingStay) (decimal.Decimal, error) {
	if rule == nil {
		return decimal.Zero, nil
	}
	if rule.IsPercentage {
		// pct of the price before VAT: price / (1 + vat/100) * pct/100
		pct := numericToDecimal(rule.Percentage)
		vat := numericToDecimal(rule.VatPercentage)
		return roomPrice.Mul(pct).Div(hundred.Add(vat)).Round(2), nil
	}
	amount, err := s.exchangeSvc.Convert(ctx, numericToDecimal(rule.Amount), rule.Currency, stay.Currency, stay.CheckOut.Format("2006-01"))
	if err != nil {
		return decimal.Zero, err
	}
	return amount.Mul(fixedTaxUnits(rule.FixedBasis.String, stay)).Round(2), nil
}

// RoomPrice splits the city tax a rule charges out of an amount that includes it.
func (s *CityTaxService) RoomPrice(ctx context.Context, rule *sqlc.Expense, total decimal.Decimal, stay BookingStay) (decimal.Decimal, error) {
	if rule == nil {
		return total, nil
	}
	if rule.IsPercentage {
		// total = price * (1 + pct/(100+vat))
		pct := numericToDecimal(rule.Percentage)
		vat := numericToDecimal(rule.VatPercentage)
		return total.Mul(hundred.Add(vat)).Div(hundred.Add(vat).Add(pct)).Round(2), nil
	}
	// A fixed tax doesn't depend on the price.
	tax, err := s.Tax(ctx, rule, total, stay)
	if err != nil {
		return decimal.Zero, err
	}
	return total.Sub(tax), nil
}

func fixedTaxUnits(basis string, stay BookingStay) decimal.Decimal {
	switch basis {
	case "booking":
		return decimal.NewFromInt(1)
	case "night":
		return decimal.NewFromInt(int64(stay.Nights))
	default: // guest_night
		return decimal.NewFromInt(int64(stay.Nights * max(stay.Guests, 1)))
	}
}

// Recalculate re-applies the property's city tax to all its Booking.com
// bookings after a city tax expense changed: each booking's gross and net become
// its room price plus the tax, less its fees for the net. A payout imported
// before any city tax applied has the tax split out of its price first.
func (s *CityTaxService) Recalculate(ctx context.Context, propertyID pgtype.UUID) error {
	rules, err := s.Rules(ctx, propertyID)
	if err != nil {
		return err
	}
	bookings, err := s.queries.ListBookingsForCityTax(ctx, propertyID)
	if err != nil {
		return err
	}
	for _, b := range bookings {
		rule := rules.Active(b.CheckOut.Time)
		stay := BookingStay{
			Nights:   int(b.Nights),
			Guests:   int(b.Guests.Int32),
			Currency: b.Currency,
			CheckOut: b.CheckOut.Time,
		}
		price := numericToDecimal(b.Price)
		priceIncludesTax := b.PriceIncludesCityTax
		if priceIncludesTax {
			if rule == nil {
				continue // still nothing to split the tax out with
			}
			if price, err = s.RoomPrice(ctx, rule, price, stay); err != nil {
				return err
			}
			priceIncludesTax = false
		}
		tax, err := s.Tax(ctx, rule, price, stay)
		if err != nil {
			return err
		}
		gross := price.Add(tax)
		net := gross.Sub(numericToDecimal(b.PlatformFee))
		if !b.PriceIncludesCityTax && tax.Equal(numericToDecimal(b.CityTax)) && gross.Equal(numericToDecimal(b.GrossAmount)) && net.Equal(numericToDecimal(b.NetAmount)) {
			continue
		}
		if err := s.queries.UpdateBookingCityTax(ctx, sqlc.UpdateBookingCityTaxParams{
			ID:                   b.ID,
			CityTax:              decimalFromFloat(tax.InexactFloat64()),
			GrossAmount:          decimalFromFloat(gross.InexactFloat64()),
			NetAmount:            decimalFromFloat(net.InexactFloat64()),
			Price:                decimalFromFloat(price.InexactFloat64()),
			PriceIncludesCityTax: priceIncludesTax,
		}); err != nil {
			return err
		}
	}
	return nil
}
