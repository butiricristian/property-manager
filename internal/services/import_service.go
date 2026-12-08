package services

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/extrame/xls"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"
	"github.com/xuri/excelize/v2"

	"github.com/cristianbutiri/property-manager-v2/internal/database/sqlc"
)

var errSkipRow = fmt.Errorf("row skipped")

type ImportService struct {
	queries *sqlc.Queries
	cityTax *CityTaxService
}

func NewImportService(q *sqlc.Queries, cityTax *CityTaxService) *ImportService {
	return &ImportService{queries: q, cityTax: cityTax}
}

type ImportResult struct {
	Imported int `json:"imported"`
	Skipped  int `json:"skipped"`
	Errors   int `json:"errors"`
}

type PayoutData struct {
	Gross      float64
	Commission float64
	Net        float64
}

func (s *ImportService) ImportFile(ctx context.Context, propertyID pgtype.UUID, platform string, filename string, reader io.Reader) (*ImportResult, error) {
	var records [][]string
	var err error

	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".xlsx":
		records, err = readExcelX(reader)
	case ".xls":
		records, err = readXLS(reader)
	default:
		records, err = readCSV(reader)
	}
	if err != nil {
		return nil, err
	}

	if len(records) < 2 {
		return &ImportResult{}, nil
	}

	header := records[0]
	log.Printf("[import] file=%s format=%s platform=%s rows=%d", filename, ext, platform, len(records)-1)
	log.Printf("[import] header: %v", header)
	result := &ImportResult{}

	var cityTaxRules CityTaxRules
	if platform == "booking" {
		if cityTaxRules, err = s.cityTax.Rules(ctx, propertyID); err != nil {
			return nil, err
		}
	}

	for i, row := range records[1:] {
		var params sqlc.UpsertBookingParams
		var parseErr error

		switch platform {
		case "booking":
			params, parseErr = s.parseBookingWithCityTax(ctx, header, row, propertyID, nil, cityTaxRules)
		case "airbnb":
			params, parseErr = parseAirbnbRow(header, row, propertyID)
		default:
			return nil, fmt.Errorf("unsupported platform: %s", platform)
		}

		if parseErr != nil {
			if errors.Is(parseErr, errSkipRow) {
				result.Skipped++
			} else {
				log.Printf("[import] row %d parse error: %v | row data: %v", i+2, parseErr, row)
				result.Errors++
			}
			continue
		}

		_, err := s.queries.UpsertBooking(ctx, params)
		if err != nil {
			log.Printf("[import] row %d db error: %v", i+2, err)
			result.Errors++
			continue
		}
		result.Imported++
	}

	return result, nil
}

func (s *ImportService) ImportFileWithPayouts(ctx context.Context, propertyID pgtype.UUID, platform string, filename string, reader io.Reader, payoutsFilename string, payoutsReader io.Reader) (*ImportResult, error) {
	payouts, err := parsePayoutsFile(payoutsFilename, payoutsReader)
	if err != nil {
		return nil, fmt.Errorf("failed to parse payouts file: %w", err)
	}
	log.Printf("[import] parsed %d payout entries", len(payouts))

	var records [][]string
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".xlsx":
		records, err = readExcelX(reader)
	case ".xls":
		records, err = readXLS(reader)
	default:
		records, err = readCSV(reader)
	}
	if err != nil {
		return nil, err
	}

	if len(records) < 2 {
		return &ImportResult{}, nil
	}

	header := records[0]
	log.Printf("[import] file=%s format=%s platform=%s rows=%d", filename, ext, platform, len(records)-1)
	result := &ImportResult{}

	var cityTaxRules CityTaxRules
	if platform == "booking" {
		if cityTaxRules, err = s.cityTax.Rules(ctx, propertyID); err != nil {
			return nil, err
		}
	}

	for i, row := range records[1:] {
		var params sqlc.UpsertBookingParams
		var parseErr error

		switch platform {
		case "booking":
			params, parseErr = s.parseBookingWithCityTax(ctx, header, row, propertyID, payouts, cityTaxRules)
		case "airbnb":
			params, parseErr = parseAirbnbRow(header, row, propertyID)
		default:
			return nil, fmt.Errorf("unsupported platform: %s", platform)
		}

		if parseErr != nil {
			if errors.Is(parseErr, errSkipRow) {
				result.Skipped++
			} else {
				log.Printf("[import] row %d parse error: %v | row data: %v", i+2, parseErr, row)
				result.Errors++
			}
			continue
		}

		_, err := s.queries.UpsertBooking(ctx, params)
		if err != nil {
			log.Printf("[import] row %d db error: %v", i+2, err)
			result.Errors++
			continue
		}
		result.Imported++
	}

	return result, nil
}

func parsePayoutsFile(filename string, reader io.Reader) (map[string]PayoutData, error) {
	var records [][]string
	var err error

	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".xlsx":
		records, err = readExcelX(reader)
	case ".xls":
		records, err = readXLS(reader)
	default:
		records, err = readCSV(reader)
	}
	if err != nil {
		return nil, err
	}

	if len(records) < 2 {
		return map[string]PayoutData{}, nil
	}

	header := records[0]
	refIdx := findColumn(header, "reference number", "booking number", "reservation number", "număr rezervare")
	amountIdx := findColumn(header, "amount", "sumă")
	commissionIdx := findColumn(header, "commission", "comision")
	paymentFeeIdx := findColumn(header, paymentFeeColumns...)
	netIdx := findColumn(header, "net")

	if refIdx < 0 {
		return nil, fmt.Errorf("payouts file missing 'Reference number' column")
	}

	payouts := make(map[string]PayoutData, len(records)-1)
	for _, row := range records[1:] {
		ref := getField(row, refIdx)
		if ref == "" {
			continue
		}
		payouts[ref] = PayoutData{
			Gross:      parseAmount(getField(row, amountIdx)),
			Commission: math.Abs(parseAmount(getField(row, commissionIdx))) + math.Abs(parseAmount(getField(row, paymentFeeIdx))),
			Net:        parseAmount(getField(row, netIdx)),
		}
	}
	return payouts, nil
}

func readCSV(reader io.Reader) ([][]string, error) {
	csvReader := csv.NewReader(reader)
	csvReader.LazyQuotes = true
	csvReader.TrimLeadingSpace = true

	records, err := csvReader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("failed to parse CSV: %w", err)
	}
	for _, row := range records {
		for i := range row {
			row[i] = repairDoubleUTF8(row[i])
		}
	}
	return records, nil
}

// repairDoubleUTF8 undoes UTF-8 text that was read as Latin-1 and encoded again,
// as Booking.com's Romanian payouts export is ("NumÄr" for "Număr"). Text that
// isn't double-encoded comes back unchanged.
func repairDoubleUTF8(s string) string {
	b := make([]byte, 0, len(s))
	nonASCII := false
	for _, r := range s {
		if r > 0xFF {
			return s
		}
		if r >= 0x80 {
			nonASCII = true
		}
		b = append(b, byte(r))
	}
	if !nonASCII || !utf8.Valid(b) {
		return s
	}
	return string(b)
}

func readExcelX(reader io.Reader) ([][]string, error) {
	f, err := excelize.OpenReader(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to open xlsx file: %w", err)
	}
	defer f.Close()

	sheet := f.GetSheetName(0)
	rows, err := f.GetRows(sheet)
	if err != nil {
		return nil, fmt.Errorf("failed to read xlsx sheet: %w", err)
	}
	return rows, nil
}

func readXLS(reader io.Reader) ([][]string, error) {
	// extrame/xls requires a file on disk, so write to a temp file
	tmp, err := os.CreateTemp("", "import-*.xls")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	if _, err := io.Copy(tmp, reader); err != nil {
		return nil, fmt.Errorf("failed to write temp file: %w", err)
	}
	tmp.Close()

	wb, err := xls.Open(tmp.Name(), "utf-8")
	if err != nil {
		return nil, fmt.Errorf("failed to open xls file: %w", err)
	}

	sheet := wb.GetSheet(0)
	if sheet == nil {
		return nil, fmt.Errorf("xls file has no sheets")
	}

	// First pass: determine max columns from all rows
	maxCols := 0
	for i := 0; i <= int(sheet.MaxRow); i++ {
		row := sheet.Row(i)
		if row == nil {
			continue
		}
		if lc := row.LastCol(); lc > maxCols {
			maxCols = lc
		}
	}

	log.Printf("[import/xls] sheets=%d maxRow=%d maxCols=%d", wb.NumSheets(), sheet.MaxRow, maxCols)

	// If LastCol didn't work, try reading with a fixed column count
	if maxCols == 0 {
		maxCols = 20 // reasonable upper bound for booking exports
	}

	var records [][]string
	for i := 0; i <= int(sheet.MaxRow); i++ {
		row := sheet.Row(i)
		if row == nil {
			continue
		}
		var cells []string
		allEmpty := true
		for j := 0; j < maxCols; j++ {
			val := row.Col(j)
			if val != "" {
				allEmpty = false
			}
			cells = append(cells, val)
		}
		if !allEmpty {
			records = append(records, cells)
		}
	}

	if len(records) > 0 {
		log.Printf("[import/xls] first row: %v", records[0])
	}

	return records, nil
}

// cedillaToComma maps the cedilla forms of Romanian ş/ţ, which exports still mix
// in, to the comma-below letters the column names are written with.
var cedillaToComma = strings.NewReplacer("ş", "ș", "ţ", "ț", "Ş", "Ș", "Ţ", "Ț")

func findColumn(header []string, names ...string) int {
	for i, h := range header {
		normalized := strings.ToLower(cedillaToComma.Replace(strings.TrimSpace(strings.TrimPrefix(h, "\ufeff"))))
		for _, name := range names {
			if normalized == name {
				return i
			}
		}
	}
	return -1
}

func getField(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[idx])
}

func parseAmount(s string) float64 {
	s = strings.TrimSpace(s)
	// Strip currency codes/symbols (prefix or suffix)
	for _, code := range []string{"EUR", "USD", "GBP", "RON", "LEI"} {
		s = strings.TrimPrefix(s, code)
		s = strings.TrimSuffix(s, code)
	}
	s = strings.ReplaceAll(s, " ", "")
	s = strings.TrimLeft(s, "€$£")
	s = strings.TrimRight(s, "€$£")

	// Detect format by finding the last separator character.
	// The last separator is always the decimal separator;
	// any earlier separators are thousands grouping.
	lastComma := strings.LastIndex(s, ",")
	lastDot := strings.LastIndex(s, ".")

	switch {
	case lastComma > lastDot:
		// European: "1.234,56" → remove dots, replace comma with dot
		s = strings.ReplaceAll(s, ".", "")
		s = strings.Replace(s, ",", ".", 1)
	case lastDot > lastComma:
		// US/UK: "1,234.56" → remove commas
		s = strings.ReplaceAll(s, ",", "")
	default:
		// No separators, or only one type — just replace comma with dot
		s = strings.ReplaceAll(s, ",", ".")
	}

	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// paymentFeeColumns name the fee Booking.com charges for processing a payout,
// which the payouts export lists apart from the commission.
var paymentFeeColumns = []string{"payment fee", "payments service fee", "payment service fee", "payment charge", "taxă pentru servicii aferente plăților"}

// bookingRow is a parsed Booking.com row before its city tax is applied.
type bookingRow struct {
	params sqlc.UpsertBookingParams
	// The gross and net already include the city tax, as payouts do.
	includesCityTax bool
	// The gross is only estimated from the room rate.
	estimatedGross bool
}

// parseBookingWithCityTax parses a Booking.com row and applies the property's
// city tax to it.
func (s *ImportService) parseBookingWithCityTax(ctx context.Context, header, row []string, propertyID pgtype.UUID, payouts map[string]PayoutData, rules CityTaxRules) (sqlc.UpsertBookingParams, error) {
	parsed, err := parseBookingComRow(header, row, propertyID, payouts)
	if err != nil {
		return sqlc.UpsertBookingParams{}, err
	}
	p := &parsed.params
	stay := BookingStay{
		Nights:   int(p.Nights),
		Guests:   int(p.Guests.Int32),
		Currency: p.Currency,
		CheckOut: p.CheckOut.Time,
	}
	if !p.Guests.Valid {
		// Payouts don't list guests; an earlier import may have.
		if guests, err := s.queries.GetBookingGuests(ctx, sqlc.GetBookingGuestsParams{Platform: "booking", PlatformReference: p.PlatformReference}); err == nil {
			stay.Guests = int(guests.Int32)
		}
	}
	rule := rules.Active(stay.CheckOut)

	gross := numericToDecimal(p.GrossAmount)
	var tax decimal.Decimal
	if parsed.includesCityTax {
		price, err := s.cityTax.RoomPrice(ctx, rule, gross, stay)
		if err != nil {
			return sqlc.UpsertBookingParams{}, err
		}
		tax = gross.Sub(price)
		p.Price = decimalFromFloat(price.InexactFloat64())
		// Without a city tax to split out, the price keeps it until one is added.
		p.PriceIncludesCityTax = rule == nil
	} else {
		tax, err = s.cityTax.Tax(ctx, rule, numericToDecimal(p.Price), stay)
		if err != nil {
			return sqlc.UpsertBookingParams{}, err
		}
		p.GrossAmount = decimalFromFloat(gross.Add(tax).InexactFloat64())
		p.NetAmount = decimalFromFloat(numericToDecimal(p.NetAmount).Add(tax).InexactFloat64())
	}
	p.CityTax = decimalFromFloat(tax.InexactFloat64())
	if parsed.estimatedGross {
		p.EstimatedGrossAmount = p.GrossAmount
	}
	return parsed.params, nil
}

func parseBookingComRow(header, row []string, propertyID pgtype.UUID, payouts map[string]PayoutData) (bookingRow, error) {
	typeIdx := findColumn(header, "type", "tip")
	refIdx := findColumn(header, "reservation number", "booking number", "reservation id", "book number", "reference number", "numărul rezervării", "număr rezervare")
	guestIdx := findColumn(header, "booker name", "guest name", "guest name(s)", "guest", "booked by", "rezervat de", "numele clientului", "nume oaspete")
	checkInIdx := findColumn(header, "arrival", "check-in", "checkin")
	checkOutIdx := findColumn(header, "departure", "check-out", "checkout")
	amountIdx := findColumn(header, "original amount", "total payment", "total price", "price", "amount", "total", "preț", "sumă")
	priceIdx := findColumn(header, "final amount")
	commissionIdx := findColumn(header, "commission", "commission amount", "valoare comision", "comision")
	commissionPctIdx := findColumn(header, "commission %", "commission%", "comision %")
	paymentFeeIdx := findColumn(header, paymentFeeColumns...)
	netIdx := findColumn(header, "net")
	currencyIdx := findColumn(header, "currency", "moneda")
	statusIdx := findColumn(header, "status", "booking status", "reservation status", "statut", "statusul rezervării")
	nightsIdx := findColumn(header, "duration (nights)", "nights", "number of nights")
	guestsIdx := findColumn(header, "persons", "persoane", "guests", "number of guests")

	// Detect reservations page format: no "type" column, has "commission %" column,
	// and no "final amount"/"net" columns (statement has those)
	isReservationsPage := typeIdx < 0 && commissionPctIdx >= 0 && priceIdx < 0 && netIdx < 0

	// Skip non-reservation rows in reservations statement exports
	if typeIdx >= 0 {
		rowType := strings.ToLower(getField(row, typeIdx))
		if rowType != "" && rowType != "reservation" && rowType != "rezervare" {
			return bookingRow{}, errSkipRow
		}
	}

	ref := getField(row, refIdx)
	if ref == "" {
		return bookingRow{}, fmt.Errorf("missing booking reference")
	}

	checkIn, err := parseDate(getField(row, checkInIdx))
	if err != nil {
		return bookingRow{}, fmt.Errorf("invalid check-in date: %w", err)
	}
	checkOut, err := parseDate(getField(row, checkOutIdx))
	if err != nil {
		return bookingRow{}, fmt.Errorf("invalid check-out date: %w", err)
	}

	nights := int32(math.Round(checkOut.Sub(checkIn).Hours() / 24))
	if nightsIdx >= 0 {
		if n, err := strconv.Atoi(getField(row, nightsIdx)); err == nil && n > 0 {
			nights = int32(n)
		}
	}

	// The payouts export's amount is what the guest paid, city tax included.
	// Every other export lists the room price alone.
	includesCityTax := netIdx >= 0 && paymentFeeIdx >= 0 && priceIdx < 0

	gross := parseAmount(getField(row, amountIdx))
	price := gross
	if priceIdx >= 0 {
		if parsed := parseAmount(getField(row, priceIdx)); parsed != 0 {
			price = parsed
		}
	}
	// The payouts export lists fees as negative amounts, and the payment fee
	// is a platform fee too.
	commission := math.Abs(parseAmount(getField(row, commissionIdx))) +
		math.Abs(parseAmount(getField(row, paymentFeeIdx)))

	// Compute commission from commission % if commission amount column is missing
	if isReservationsPage && commission == 0 && commissionPctIdx >= 0 {
		if pct := parseAmount(getField(row, commissionPctIdx)); pct > 0 {
			commission = math.Round(price*pct) / 100
		}
	}

	// Without the city tax, which is applied afterwards, the gross is the room price.
	if !includesCityTax {
		gross = price
	}
	net := round2(gross - commission)
	if netIdx >= 0 {
		if parsed := parseAmount(getField(row, netIdx)); parsed != 0 {
			net = parsed
		}
	}

	if payouts != nil {
		if pd, ok := payouts[ref]; ok {
			gross = pd.Gross
			commission = pd.Commission
			net = pd.Net
			price = gross
			includesCityTax = true
		}
	}

	var guests pgtype.Int4
	if n, err := strconv.Atoi(getField(row, guestsIdx)); err == nil && n > 0 {
		guests = pgtype.Int4{Int32: int32(n), Valid: true}
	}

	status := "confirmed"
	if statusIdx >= 0 {
		s := strings.ToLower(getField(row, statusIdx))
		if strings.Contains(s, "cancel") {
			status = "cancelled"
		}
	}

	// Try to detect currency from the amount field if no dedicated currency column
	currency := getField(row, currencyIdx)
	if currency == "" {
		currency = detectCurrency(getField(row, amountIdx))
	}

	return bookingRow{params: sqlc.UpsertBookingParams{
		PropertyID:        propertyID,
		Platform:          "booking",
		PlatformReference: ref,
		GuestName:         getField(row, guestIdx),
		CheckIn:           pgtype.Date{Time: checkIn, Valid: true},
		CheckOut:          pgtype.Date{Time: checkOut, Valid: true},
		Nights:            nights,
		GrossAmount:       decimalFromFloat(gross),
		PlatformFee:       decimalFromFloat(commission),
		NetAmount:         decimalFromFloat(net),
		Currency:          currencyOrDefault(currency, "EUR"),
		Status:            status,
		Price:             decimalFromFloat(price),
		CityTax:           decimalFromFloat(0),
		Guests:            guests,
	}, includesCityTax: includesCityTax, estimatedGross: isReservationsPage}, nil
}

func round2(f float64) float64 {
	return math.Round(f*100) / 100
}

func detectCurrency(amountStr string) string {
	s := strings.ToUpper(strings.TrimSpace(amountStr))
	if strings.Contains(s, "€") || strings.Contains(s, "EUR") {
		return "EUR"
	}
	if strings.Contains(s, "$") || strings.Contains(s, "USD") {
		return "USD"
	}
	if strings.Contains(s, "£") || strings.Contains(s, "GBP") {
		return "GBP"
	}
	if strings.Contains(s, "RON") || strings.Contains(s, "LEI") {
		return "RON"
	}
	return ""
}

func currencyOrDefault(val, fallback string) string {
	val = strings.TrimSpace(strings.ToUpper(val))
	if val == "" {
		return fallback
	}
	return val
}

func parseAirbnbRow(header, row []string, propertyID pgtype.UUID) (sqlc.UpsertBookingParams, error) {
	typeIdx := findColumn(header, "tip", "type", "status")
	refIdx := findColumn(header, "cod de confirmare", "confirmation code", "reservation code")
	guestIdx := findColumn(header, "oaspete", "guest", "guest name", "guest first name")
	checkInIdx := findColumn(header, "data de început", "start date", "check-in", "date")
	checkOutIdx := findColumn(header, "data de sfârșit", "end date", "check-out")
	// "Suma" is the co-host payout amount; "Câștiguri brute" is 0 for co-host rows
	amountIdx := findColumn(header, "suma", "amount", "total", "gross earnings", "câștiguri brute")
	hostFeeIdx := findColumn(header, "taxa de servicii", "host fee", "service fee", "host service fee")
	nightsIdx := findColumn(header, "nopți", "nights", "number of nights")
	currencyIdx := findColumn(header, "moneda", "currency")

	// Skip non-booking rows (payouts, transfers, etc.)
	if typeIdx >= 0 {
		rowType := strings.ToLower(getField(row, typeIdx))
		if rowType == "payout" || strings.Contains(rowType, "transfer") {
			return sqlc.UpsertBookingParams{}, errSkipRow
		}
	}

	ref := getField(row, refIdx)
	if ref == "" {
		return sqlc.UpsertBookingParams{}, errSkipRow
	}

	checkIn, err := parseDate(getField(row, checkInIdx))
	if err != nil {
		return sqlc.UpsertBookingParams{}, fmt.Errorf("invalid start date: %w", err)
	}
	checkOut, err := parseDate(getField(row, checkOutIdx))
	if err != nil {
		return sqlc.UpsertBookingParams{}, fmt.Errorf("invalid end date: %w", err)
	}

	nights := int32(math.Round(checkOut.Sub(checkIn).Hours() / 24))
	if nightsIdx >= 0 {
		if n, err := strconv.Atoi(getField(row, nightsIdx)); err == nil && n > 0 {
			nights = int32(n)
		}
	}

	gross := parseAmount(getField(row, amountIdx))
	fee := parseAmount(getField(row, hostFeeIdx))
	net := gross - fee

	status := "confirmed"
	if typeIdx >= 0 {
		t := strings.ToLower(getField(row, typeIdx))
		if strings.Contains(t, "cancel") || strings.Contains(t, "anulat") {
			status = "cancelled"
		}
	}

	currency := getField(row, currencyIdx)

	return sqlc.UpsertBookingParams{
		PropertyID:        propertyID,
		Platform:          "airbnb",
		PlatformReference: ref,
		GuestName:         getField(row, guestIdx),
		CheckIn:           pgtype.Date{Time: checkIn, Valid: true},
		CheckOut:          pgtype.Date{Time: checkOut, Valid: true},
		Nights:            nights,
		GrossAmount:       decimalFromFloat(gross),
		PlatformFee:       decimalFromFloat(fee),
		NetAmount:         decimalFromFloat(net),
		Currency:          currencyOrDefault(currency, "EUR"),
		Status:            status,
		Price:             decimalFromFloat(gross),
		CityTax:           decimalFromFloat(0),
	}, nil
}

// romanianMonths maps the month abbreviations of Romanian exports ("1 nov. 2026")
// to the English ones time.Parse knows.
var romanianMonths = map[string]string{
	"ian": "Jan", "feb": "Feb", "mar": "Mar", "apr": "Apr", "mai": "May", "iun": "Jun",
	"iul": "Jul", "aug": "Aug", "sep": "Sep", "sept": "Sep", "oct": "Oct", "nov": "Nov", "dec": "Dec",
}

func parseDate(s string) (time.Time, error) {
	if parts := strings.Fields(strings.ToLower(s)); len(parts) == 3 {
		if month, ok := romanianMonths[strings.TrimSuffix(parts[1], ".")]; ok {
			s = parts[0] + " " + month + " " + parts[2]
		}
	}
	formats := []string{
		"2006-01-02",
		"01/02/2006",
		"02/01/2006",
		"2006/01/02",
		"Jan 2, 2006",
		"2 Jan 2006",
		"2 January 2006",
		"02-01-2006",
	}
	for _, f := range formats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized date format: %s", s)
}

func decimalFromFloat(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	scaled := int64(math.Round(f * 100))
	n.Valid = true
	n.Exp = -2
	n.Int = big.NewInt(scaled)
	return n
}
