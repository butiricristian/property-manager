ALTER TABLE bookings DROP COLUMN price_includes_city_tax;
ALTER TABLE bookings DROP COLUMN guests;
ALTER TABLE bookings DROP COLUMN city_tax;
ALTER TABLE expenses DROP COLUMN fixed_basis;
ALTER TABLE expenses DROP COLUMN vat_percentage;
DELETE FROM expenses WHERE category = 'city_tax';
ALTER TABLE expenses DROP CONSTRAINT expenses_category_check;
ALTER TABLE expenses ADD CONSTRAINT expenses_category_check
    CHECK (category IN ('electricity', 'heating', 'water', 'internet', 'maintenance', 'cleaning', 'other', 'partner_payout'));
