# Dinner recs

Plans a week of dinners: **3 options per day**. You pick one, and rating what you ate teaches the model. The model
retrains every week. The model is plain Go, with no Python. The app runs as one stateless Docker container on a home
server, and keeps all its data in a **shared PostgreSQL server** there that other home apps can use too.

## How it works

| Piece | What it does |
|---|---|
| **History** | What you actually cooked, by date. Comes from Sheets imports, your picks, and meals logged with "Something else…". |
| **Model** (`internal/model`) | Logistic regression over sparse features: the meal itself, its cuisine, protein, effort and tags, how each of those interacts with the **day of week** and the **season**, **how long since you last had it**, how often you make it, and your ratings. Features are computed *as of* each date, so training never sees the future. Older history is down-weighted (1.5-year half-life) so changes in taste show up. |
| **Training signal** | Cooked meals are positives. Negatives are meals you had on hand but didn't cook that day. Options you were shown but **passed over** count as mild negatives. **1–2★** ratings and **"never again"** are strong negatives, and **5★** gives an extra positive. |
| **Quality check** | Each retrain also fits a model with the most recent 10% of dinners held out, then replays them. Hit@3 and Hit@10 are how often what you really cooked landed in its top 3 or top 10. They're compared with a "most-cooked last year" baseline on the **Model** page. |
| **Planner** (`internal/recommend`) | For each day: slot 1 is the **best bet**, slot 2 is a strong alternative drawn from a softmax, and slot 3 is a **wildcard** that leans toward meals you haven't had in 90+ days. Options on the same day are pushed toward different cuisines and proteins. Nothing cooked in the last 10 days is suggested, and no meal repeats within a week (with a small repertoire, the planner falls back to keeping repeats at least 2 days apart). |
| **Sides** (`internal/sides`) | Each option comes with 0–2 suggested sides, based on how often you've served each side with that meal (recent dinners count more) and the meal's **usual sides**, which you set by hand and which always come first. Meals usually served without sides, or marked that way, get none. It prefers mixing kinds (a starch and a vegetable rather than two starches) and avoids repeating a side across the week, across a day's options, or from the last few days. Sides don't affect which main dishes are suggested, and there's nothing to retrain: your picks and edits count from the next plan. |
| **Schedule** | Every `RETRAIN_DAY` at `RETRAIN_HOUR` local time it retrains, then plans this week and next. It also retrains at startup if the model is missing or more than a week old. |

## Using it

- **Week**: tap an option to choose it. **Something else…** lets you log what you really made, mark a no-cook day,
  or reroll a day's options. Past dinners without a rating are listed at the top under "How was dinner?".
- **Sides**: picking an option logs its suggested sides. Under **Edit sides** you can drop them or add others, and
  "Something else…" takes sides too. The **Sides** page lets you rename sides, set their kind (starch, veg, salad,
  bread, other) or retire them. On a meal's page you can set its usual sides or mark it as served without sides.
- **Meals**: search, edit cuisine/protein/effort/tags, retire meals you no longer make, and **merge duplicates** (they're
  detected for you). A merge also remembers the old spelling, so future imports map it correctly.
- **Model**: version history with quality metrics, the strongest learned signals, and **Retrain now**.
- **Import**: upload CSVs exported from Google Sheets. It previews by default and only saves when you tick Save.

## Importing your history

The importer is built for a dinner log kept in Google Sheets as one workbook per year, with one tab per week. Tabs are
named `M-N` (month, week number), with Meal and Notes columns for Monday through Sunday. Download each workbook as
`.xlsx` (*File → Download → Microsoft Excel*), keep the year in the file name, and import it on the **Import** page or
with the CLI:

```sh
./dinnerrecs import import/*.xlsx           # dry run: shows what it would do
./dinnerrecs import -commit import/*.xlsx   # save
./dinnerrecs dupes                          # likely duplicate meals
```

**Which week a tab means.** A tab like `9-1` can mean the week of the first Monday of September, or the week
containing September 1st. The importer chooses per month by checking which reading puts the holidays mentioned in the
tabs on their real dates (Thanksgiving, Christmas Eve, Easter, Super Bowl, Mother's Day…). It also won't let two tabs
claim the same week. The "Week" cell inside a tab is ignored, because it's often left over from a copied tab. January
tabs at the top of a workbook count as the following year. Template, Ideas and wishlist tabs are skipped.

**Which meal an entry means, and which sides came with it,** is decided by four files in
`internal/importer/cleanup/data/`:

| File | What it holds |
|---|---|
| `meals.txt` | Your canonical meals, with cuisine, protein, effort and tags: `name \| cuisine \| protein \| effort \| tags`. |
| `meal_map.txt` | Raw entries as written in your sheets, each mapped to a meal or to a marker: `!takeout`, `!out` (restaurants, other people's houses, events), `!away` (trips), `!leftovers`, or `!vague` (doesn't say what was eaten; ignored). |
| `sides.txt` | Your sides and their kind: `name \| starch/veg/salad/bread/other`. |
| `side_map.txt` | Side text as written in your sheets, mapped to a side or to `!ignore` (toppings like cheese or salsa, notes, parts of the main dish). |

These files describe your household, so they're **git-ignored**. Start from the committed `*.example.txt` files,
which the app uses when your own versions are missing. Your files are compiled into the binary, and `make deploy`
copies them to the server, so they go into its image too.

Entries not in the map fall back to the main dish before the first `,` / `and` / `+` / `-`, so "Chili, cornbread"
becomes Chili. After that comes a typo-tolerant match ("Chiken Alfredo" → Chicken Alfredo). Anything still
unrecognized is imported as typed and listed under **NOT IN MAPPING**. Add it to the map and re-import; re-importing
never duplicates anything.

**Sides** are read from whatever follows the main dish: "Hamburger steak, baked potato, carrots" is Hamburger Steak
with Baked Potato and Carrots. The longest known phrase wins, so "mac and cheese" is one side. Typos are tolerated.
Side text that isn't recognized is skipped and listed under **SIDES NOT IN MAPPING**. Importing the same files
again attaches sides to dinners that were imported without them, so you can improve the side map and re-import at
any time.

CSV exports work too: either one row per dinner (`Date`, `Meal`, optional `Cuisine`/`Protein`/`Tags`/`Rating`/`Notes`)
or one row per week (`Week of` plus weekday columns).

## Running

```sh
make test           # starts a throwaway local Postgres (make dev-db), then runs all tests
make run            # local dev server on :8080 against that dev database
make dev-db-stop    # remove the dev Postgres container (its data volume stays)
```

Configuration lives in environment variables. On the server they're read from `.env` next to `docker-compose.yml`
(see `.env.example`):
- `DATABASE_URL` (required)
- `TZ`, e.g. `America/New_York` (default UTC). "Today" and the retrain schedule use it.
- `APP_PORT`: the host port (default 8080)
- `RETRAIN_DAY` (default sunday)
- `RETRAIN_HOUR` (default 3)
- `PORT` (default 8080)
- `DEBUG=1` for request logging

Schema changes are numbered SQL files in `internal/store/migrations/`, applied automatically at startup. Port 8080 is
published on the host only, and there's no auth, which is fine on a home LAN.

## Your server

Deploy commands run from your laptop over ssh. Copy `local.mk.example` to `local.mk` (git-ignored) and set `HOST` to
your server's ssh target, such as `me@myserver.local`. You can also pass it on each call: `make deploy HOST=...`.

## Reaching it over Tailscale (optional)

`compose.tailscale.yml` adds a Tailscale sidecar. The app joins the sidecar's network, so it also shows up on your
tailnet at `https://dinner.<tailnet>.ts.net`, with a certificate from Tailscale. The LAN port keeps working. To turn it on:

1. Create an auth key at <https://login.tailscale.com/admin/settings/keys>. Make it reusable, and tag it with a tag
   your ACLs allow (`tag:container` by default).
2. Add it to the server's `.env`. Piping it in over ssh keeps it out of your shell history:
   ```sh
   ssh $HOST 'cat >> ~/dinnerrecs/.env'    # paste the lines below, then press Ctrl-D
   COMPOSE_FILE=docker-compose.yml:compose.tailscale.yml
   TS_AUTHKEY=tskey-auth-...
   ```
   Optional settings: `TS_HOSTNAME` (default `dinner`) and `TS_TAG` (default `tag:container`).
3. The LAN port moves from the app container to the sidecar. So the first time, remove the old container, then deploy:
   ```sh
   ssh $HOST 'docker rm -f dinnerrecs' && make deploy
   make ts-status                          # shows the tailnet name and the serve config
   ```

By default the app is reachable only from devices on your tailnet. `TS_SERVE=funnel` publishes it to the whole
internet through Tailscale Funnel. **The app has no login**, so anyone with the URL could change your plans and meals.
Leave Funnel off unless you add authentication in front of it.

To turn Tailscale off again, remove the `COMPOSE_FILE` line, run `ssh $HOST 'cd ~/dinnerrecs && docker compose -f docker-compose.yml -f compose.tailscale.yml down'`,
and then run `make deploy`.

## The shared PostgreSQL server

`deploy/postgres/` is its own Compose stack, kept in `~/postgres` on the server:
- **`postgres`**: listens on port 5432 for SQL clients on the LAN. For apps on the `pg` Docker network, the host name is `postgres`.
- **`postgres-backup`**: dumps every database, plus roles, every night at 2am into the `pgbackups` volume, and keeps 14 days.

Each app gets its own login role and database, and can't connect to any other app's database.

**First-time setup** (from this repo on your laptop, with `HOST` set):

```sh
# 1. Superuser password, created on the server so it never leaves it:
ssh $HOST 'mkdir -p ~/postgres && umask 077 && echo "POSTGRES_PASSWORD=$(openssl rand -hex 24)" > ~/postgres/.env'
make deploy-db                      # copy the stack over, create the pg network, start it

# 2. The app's database, with its URL saved straight into the app's .env:
ssh $HOST 'mkdir -p ~/dinnerrecs'
ssh $HOST 'cd ~/postgres && ./new-app-db.sh dinnerrecs' | grep -o 'DATABASE_URL=.*' \
  | ssh $HOST 'umask 077 && cat > ~/dinnerrecs/.env'
ssh $HOST 'echo TZ=America/New_York >> ~/dinnerrecs/.env'   # your time zone

# 3. The app and your history:
make deploy
make import-remote FILES="import/*.xlsx" COMMIT=1
ssh $HOST 'docker exec dinnerrecs /dinnerrecs train && docker exec dinnerrecs /dinnerrecs plan'
```

Optionally, add `TZ=...` to `~/postgres/.env` too, so nightly backups run at 2am your time.

**Another app**: run `make db-create-app NAME=<app>`. Then join that app's compose file to the external `pg` network and
connect to `postgres:5432` with the printed URL.

**Connecting from a laptop**: point any SQL client (psql, DBeaver, TablePlus…) at `<server>:5432` with an app's role,
or run `make psql DB=dinnerrecs` for a superuser shell on the server. Don't forward port 5432 on the router.

**Backups**:
- `make backup` copies the newest nightly dumps to `./backups/YYYY-MM-DD/`.
- For a dump right now, run `ssh $HOST 'cd ~/postgres && docker compose exec backup sh /backup.sh now'`.
- To restore one database: `pg_restore --clean --if-exists -d <db> <db>.dump`. Run it with the superuser, inside the backup container or from a laptop.
- `globals.sql` recreates the roles.
