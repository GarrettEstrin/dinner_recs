-- Sides served with dinners, learned from imports and picks, plus each meal's
-- hand-picked "usual sides".
CREATE TABLE sides (
	id     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	name   TEXT NOT NULL,
	key    TEXT NOT NULL UNIQUE,
	kind   TEXT NOT NULL DEFAULT 'other' CHECK (kind IN ('starch', 'veg', 'salad', 'bread', 'other')),
	active BOOLEAN NOT NULL DEFAULT true
);

-- Alternative spellings that resolve to a side.
CREATE TABLE side_aliases (
	key     TEXT PRIMARY KEY,
	side_id BIGINT NOT NULL REFERENCES sides(id) ON DELETE CASCADE
);

-- Sides actually served with a logged dinner.
CREATE TABLE history_sides (
	history_id BIGINT NOT NULL REFERENCES history(id) ON DELETE CASCADE,
	side_id    BIGINT NOT NULL REFERENCES sides(id) ON DELETE CASCADE,
	PRIMARY KEY (history_id, side_id)
);
CREATE INDEX history_sides_side ON history_sides(side_id);

-- A meal's usual sides, edited by hand on the meal page.
CREATE TABLE meal_sides (
	meal_id BIGINT NOT NULL REFERENCES meals(id) ON DELETE CASCADE,
	side_id BIGINT NOT NULL REFERENCES sides(id) ON DELETE CASCADE,
	PRIMARY KEY (meal_id, side_id)
);

-- Sides suggested with each plan option.
CREATE TABLE plan_option_sides (
	option_id BIGINT NOT NULL REFERENCES plan_options(id) ON DELETE CASCADE,
	side_id   BIGINT NOT NULL REFERENCES sides(id) ON DELETE CASCADE,
	position  SMALLINT NOT NULL,
	PRIMARY KEY (option_id, side_id)
);

-- One-pot meals (pizza, lasagna...) that never get suggested sides.
ALTER TABLE meals ADD COLUMN no_sides BOOLEAN NOT NULL DEFAULT false;
