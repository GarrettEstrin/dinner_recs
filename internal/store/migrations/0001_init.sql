-- Meals the household cooks.
CREATE TABLE meals (
	id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	name       TEXT NOT NULL,
	key        TEXT NOT NULL UNIQUE,
	cuisine    TEXT NOT NULL DEFAULT '',
	protein    TEXT NOT NULL DEFAULT '',
	effort     SMALLINT NOT NULL DEFAULT 2 CHECK (effort BETWEEN 1 AND 3), -- 1 quick, 2 normal, 3 project
	tags       TEXT NOT NULL DEFAULT '',                                 -- comma separated, normalized
	active     BOOLEAN NOT NULL DEFAULT true,
	created_at DATE NOT NULL DEFAULT CURRENT_DATE
);

-- Alternative spellings that resolve to a meal (populated by imports and merges).
CREATE TABLE meal_aliases (
	key     TEXT PRIMARY KEY,
	meal_id BIGINT NOT NULL REFERENCES meals(id) ON DELETE CASCADE
);
CREATE INDEX meal_aliases_meal ON meal_aliases(meal_id);

-- What was actually cooked, and when.
CREATE TABLE history (
	id      BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	meal_id BIGINT NOT NULL REFERENCES meals(id) ON DELETE CASCADE,
	date    DATE NOT NULL,
	source  TEXT NOT NULL CHECK (source IN ('import', 'plan', 'manual')),
	UNIQUE (meal_id, date)
);
CREATE INDEX history_date ON history(date);

CREATE TABLE plans (
	id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	week_start    DATE NOT NULL UNIQUE,
	model_version INTEGER NOT NULL DEFAULT 0,
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE plan_options (
	id      BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	plan_id BIGINT NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
	date    DATE NOT NULL,
	slot    SMALLINT NOT NULL,
	meal_id BIGINT NOT NULL REFERENCES meals(id) ON DELETE CASCADE,
	score   DOUBLE PRECISION NOT NULL,
	reason  TEXT NOT NULL DEFAULT '',
	chosen  BOOLEAN NOT NULL DEFAULT false,
	UNIQUE (plan_id, date, slot)
);
CREATE INDEX plan_options_date ON plan_options(date);
CREATE INDEX plan_options_meal ON plan_options(meal_id);

-- Days with no home-cooked dinner (out, leftovers...). Unpicked options on
-- these days are not treated as rejections.
CREATE TABLE skipped_days (
	date   DATE PRIMARY KEY,
	reason TEXT NOT NULL DEFAULT ''
);

CREATE TABLE feedback (
	id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	meal_id    BIGINT NOT NULL REFERENCES meals(id) ON DELETE CASCADE,
	date       DATE NOT NULL,
	rating     SMALLINT NOT NULL CHECK (rating BETWEEN 1 AND 5),
	make_again BOOLEAN,                     -- NULL unknown
	notes      TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (meal_id, date)
);
CREATE INDEX feedback_date ON feedback(date);

-- Trained models; the app keeps the newest few.
CREATE TABLE models (
	version    INTEGER PRIMARY KEY,
	trained_at TIMESTAMPTZ NOT NULL,
	metrics    JSONB NOT NULL,
	weights    BYTEA NOT NULL
);
