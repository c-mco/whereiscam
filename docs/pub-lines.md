# 🍺 Not-at-a-pub lines

The line under "Cam's not at a pub. Weird." comes from the `pub_lines` table, not from code.
Adding a line, or switching one off, is an API call: no PR, no deploy. Every running copy
re-reads the table each minute, and the copy that took the change uses it straight away.

Lines are never deleted, only switched off. The table has a trigger that refuses `DELETE`, so
switching a line back on always brings it back as it was.

## How a line is picked

Each line has a **context**. When Cam isn't at a pub:

1. If any context applies right now (a date, being at work, a busy calendar), the line is picked
   from all the lines whose context applies, mixed together.
2. Otherwise it comes from the `general` lines, plus a few built-in ones that count the tracked
   locals ("Scanning 12 tracked locals…").
3. If a context applies but has no lines switched on, step 2 applies. If there are no general
   lines at all, the built-in ones in `internal/pub/lines.go` are used.

| Context | When it applies (Melbourne time) |
| --- | --- |
| `general` | ordinary days; also what an empty context means |
| `work` | Cam is in a `WORK_ZONES` zone in Home Assistant |
| `busy` | a `BUSY_CALENDARS` calendar has a timed event on now |
| `new-year` | 31 Dec and 1 Jan |
| `australia-day` | 26 Jan |
| `international-womens-day` | 8 Mar |
| `anzac-day` | 25 Apr |
| `sorry-day` | 26 May (National Sorry Day) |
| `reconciliation-week` | 27 May to 3 Jun |
| `mabo-day` | 3 Jun |
| `naidoc-week` | the first Sunday in July and the 7 days after |
| `melbourne-cup` | the first Tuesday in November |
| `christmas` | 24 to 26 Dec |
| `dates 05-19` | that day every year |
| `dates 12-20..01-02` | that run of days every year; may wrap past New Year |
| `dates 2027-02-26..2027-02-28` | those days in that year only, for events that move |

The live list is in the `contexts` field of `GET /api/lines`.

The `busy` lines only ever say Cam is busy. The app reads a calendar's on/off state and its
`all_day` flag (all-day events don't count), never an event's title, description, place or
people, so none of that can reach the page, the API, the database or the logs. A busy line must
never guess at what he's doing either.

## Writing the lines

The page is a joke about Cam and pubs. Keep it that way.

- **Short and funny.** One sentence, two at most, under 160 characters. Pub banter, not a speech.
  If it needs explaining, it isn't the line.
- **Ordinary days have no politics.** `general`, `work` and `busy` lines, and anything else that
  isn't tied to a date below, are light pub jokes and nothing else.
- **Take a side only on the days it matters**, and then a left-leaning one, said with a wink, not
  a lecture:
  - **Australia Day (26 Jan):** pro change the date. Cam isn't celebrating on the 26th; he'll
    raise a glass when the date moves. No flag capes.
  - **Melbourne Cup (first Tuesday in November):** against horse racing. Happy to take the day
    off, not interested in the race. The same goes for dog racing and the rest of the Spring
    Racing Carnival; use `dates` contexts for Caulfield Cup day, Cox Plate day and Derby Day if
    they're worth a line.
  - **International Women's Day (8 Mar):** pro equal pay, pro women running things.
  - **National Sorry Day, Reconciliation Week, Mabo Day, NAIDOC Week:** quiet support for First
    Nations people and land rights. Respectful first, funny only if it lands gently.
  - **Midsumma and Pride month, the Sydney Gay and Lesbian Mardi Gras weekend:** proud, warm,
    celebratory. These move each year, so use `dates YYYY-MM-DD..YYYY-MM-DD` with the year's
    real dates, checked on the event's own site.
- **Sport: Cam doesn't care, but he knows it's on.** Grand Final day, Cup Day, the footy, the
  cricket: the joke is that he's aware of the game and not interested, never that he's a fan,
  backs a team or has a tip. No team names, no scores, no player names.
- **Solemn days stay solemn.** Anzac Day lines are respectful. Lest we forget, a quiet beer, no
  edginess. Sorry Day is the same.
- **Never punch down.** No swearing, nothing mean about anyone, no real people other than Cam,
  no naming a real pub (the locals board does that), no drink-driving jokes.
- **Plain text.** No `<`, `>`, emoji walls or line breaks; the API refuses HTML and control
  characters.

Other dates that may be worth a line, at the writer's judgement: Labour Day (Victoria's, second
Monday in March), the AFL Grand Final public holiday (set yearly with `dates`; a day off he's glad of, a game he isn't watching), Easter, the end
of daylight saving. None of these call for politics; Labour Day can be pro union, gently.

## The API

The endpoints are private and stay off the public `/api` page, so it doesn't invite anyone to
guess at them. They answer 404 until `PUB_LINES_TOKEN` is set (32 or more characters) in the
app's `.env`. Every call needs `Authorization: Bearer $PUB_LINES_TOKEN`.

Limits: 5 wrong tokens from one visitor locks that visitor out for an hour; 200 changes an hour
site-wide; 2000 lines in the table; 160 characters a line. Writes are logged by line id and
context, never by text. The pre-release copy at pr.whereis.cam refuses every write.

```bash
H="Authorization: Bearer $PUB_LINES_TOKEN"

# every line, on and off, with the contexts and the length limit
curl -s -H "$H" https://whereis.cam/api/lines
# only the lines that are switched on
curl -s -H "$H" 'https://whereis.cam/api/lines?enabled=1'

# add a line (201; 409 with the existing line if it's already there)
curl -s -H "$H" -H 'Content-Type: application/json' \
  -d '{"text":"Cam is backing the bar, not the horses.","context":"melbourne-cup"}' \
  https://whereis.cam/api/lines

# switch a line off, or back on
curl -s -X POST -H "$H" https://whereis.cam/api/lines/42/disable
curl -s -X POST -H "$H" https://whereis.cam/api/lines/42/enable
```

A line is `{"id", "text", "context", "enabled", "source", "created_at", "updated_at"}`.
`source` is `seed` for the lines the table started with and `api` for added ones.

## Refreshing the lines

The fortnightly refresh is:

1. `GET /api/lines` and read every line, on and off, so nothing new repeats an old one.
2. Switch off the `general` lines that have been on longest, keeping at least 5 general lines on.
3. Add 3 to 5 new `general` lines, and new lines for any date context coming up in the next
   month that has fewer than 2 lines on, following the guidelines above.
4. For events that move (Midsumma, Mardi Gras, racing days, the Grand Final holiday), add their
   lines with that year's `dates` context once the dates are published.
