ALTER TABLE expenses DROP CONSTRAINT expenses_category_check;
ALTER TABLE expenses ADD CONSTRAINT expenses_category_check
    CHECK (category IN ('electricity', 'heating', 'water', 'internet', 'maintenance', 'cleaning', 'other', 'partner_payout', 'city_tax'));

-- A city tax is charged per Booking.com booking: a percentage of the room price
-- before the VAT included in it, or a fixed amount per guest per night, per
-- night or per booking.
ALTER TABLE expenses ADD COLUMN vat_percentage DECIMAL(5,2) NOT NULL DEFAULT 0;
ALTER TABLE expenses ADD COLUMN fixed_basis TEXT
    CHECK (fixed_basis IN ('guest_night', 'night', 'booking'));

-- The city tax on each Booking.com booking, worked out from the property's city
-- tax expense. Booking.com passes it on in the payout, so it sits inside
-- gross_amount and net_amount, but it is owed to the city hall.
ALTER TABLE bookings ADD COLUMN city_tax DECIMAL(10,2) NOT NULL DEFAULT 0;

-- Guests on the booking, when the export lists them.
ALTER TABLE bookings ADD COLUMN guests INT;

-- Set when a payout was imported before any city tax applied to it, so its
-- price still includes the tax and can only be split once a city tax is added.
ALTER TABLE bookings ADD COLUMN price_includes_city_tax BOOLEAN NOT NULL DEFAULT false;
