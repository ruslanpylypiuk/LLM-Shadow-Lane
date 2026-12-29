#!/usr/bin/env python3
"""Writes the request set for `make demo-cpu` to stdout, one chat request per line.

    python3 tools/gen_cpu_requests.py > examples/cpu/requests.jsonl

The fixture corpus is easy on purpose: a scripted server has to know the one
right answer. A real 1.5B model gets nearly all of it right at any
quantization, so a comparison finds only ties. These requests are harder for a
small model: two-step arithmetic, extraction into a strict schema, a choice
between four tools, labels with traps, and rewriting under a word limit.
Everything is synthetic and the output depends only on SEED.
"""
import datetime
import json
import random

SEED = 20261229
N = 120
SYSTEM = "You are a concise assistant."

MEETING = {
    "type": "object",
    "properties": {
        "topic": {"type": "string"},
        "date": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
        "time": {"type": "string", "pattern": "^[0-9]{2}:[0-9]{2}$"},
        "room": {"type": "string"},
        "attendees": {"type": "integer", "minimum": 1},
    },
    "required": ["topic", "date", "time", "room", "attendees"],
    "additionalProperties": False,
}

INCIDENT = {
    "type": "object",
    "properties": {
        "service": {"type": "string"},
        "severity": {"type": "string", "enum": ["minor", "major", "critical"]},
        "error_rate_percent": {"type": "number", "minimum": 0, "maximum": 100},
        "customer_facing": {"type": "boolean"},
        "minutes_until_mitigated": {"type": "integer", "minimum": 0},
    },
    "required": ["service", "severity", "error_rate_percent", "customer_facing", "minutes_until_mitigated"],
    "additionalProperties": False,
}


def fn(name, description, properties, required):
    return {
        "type": "function",
        "function": {
            "name": name,
            "description": description,
            "parameters": {"type": "object", "properties": properties, "required": required, "additionalProperties": False},
        },
    }


CURRENCIES = ["USD", "EUR", "JPY", "GBP", "UAH", "PLN"]
TOOLS = [
    fn("get_weather", "Current weather for a city.",
       {"city": {"type": "string"}, "unit": {"type": "string", "enum": ["celsius", "fahrenheit"]}}, ["city", "unit"]),
    fn("create_ticket", "Open a support ticket.",
       {"title": {"type": "string"}, "severity": {"type": "string", "enum": ["minor", "major", "critical"]}}, ["title", "severity"]),
    fn("convert_currency", "Convert an amount between two currencies.",
       {"amount": {"type": "number"}, "from": {"type": "string", "enum": CURRENCIES}, "to": {"type": "string", "enum": CURRENCIES}},
       ["amount", "from", "to"]),
    fn("schedule_meeting", "Put a meeting on the calendar.",
       {"title": {"type": "string"}, "date": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"},
        "duration_minutes": {"type": "integer", "minimum": 5}}, ["title", "date", "duration_minutes"]),
]

MONTHS = ["January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"]
CITIES = ["Kyiv", "Lisbon", "Osaka", "Nairobi", "Reykjavik", "Lima", "Tallinn", "Hanoi"]
ROOMS = ["room Dnipro", "the fourth-floor boardroom", "room B12", "the glass room next to the kitchen"]
TOPICS = ["capacity plan", "incident review", "Q1 budget", "on-call rota", "vendor contract", "release checklist"]
PEOPLE = ["Oksana", "Mateus", "Haruto", "Wanjiru", "Sigrun", "Lucia"]
SERVICES = ["checkout-api", "search-indexer", "billing-worker", "auth-gateway", "image-resizer"]
CURRENCY_WORDS = {"USD": "US dollars", "EUR": "euros", "JPY": "yen", "GBP": "pounds", "UAH": "hryvnias", "PLN": "zloty"}

REVIEWS = [
    ("The battery lasts two full days and the screen is gorgeous.", "positive"),
    ("Arrived broken, and support stopped answering after the second email.", "negative"),
    ("Great sound, but the left earbud died within a month.", "mixed"),
    ("Oh wonderful, another update that deletes my settings. Just what I wanted.", "negative"),
    ("Not bad at all for the price, I would buy it again.", "positive"),
    ("The food was cold, although the staff could not have been kinder.", "mixed"),
    ("I expected to hate it and ended up using it every day.", "positive"),
    ("It does what the box says, slowly, and crashes when you ask for more.", "negative"),
    ("Setup took five minutes and it has not dropped a call since.", "positive"),
    ("Beautiful design. Shame it cannot hold a charge past lunch.", "mixed"),
    ("Refund came through quickly, which is the only good thing I can say.", "mixed"),
    ("I have had three of these and each one failed the same way.", "negative"),
    ("Honestly the best purchase I made this year, and I buy a lot of gadgets.", "positive"),
    ("The manual is useless, but once it runs it is rock solid.", "mixed"),
    ("Sure, it works, if you enjoy restarting it every morning.", "negative"),
    ("Delivery was a week late. The chair itself is exactly as described and very comfortable.", "mixed"),
    ("My kids fight over who gets to use it, which says everything.", "positive"),
    ("Cancelled after the trial. Nothing in it that the free version does not do.", "negative"),
]

SENTENCES = [
    "Due to the fact that the deployment pipeline was experiencing a number of intermittent failures, the team made the decision to postpone the release until the following week.",
    "In the event that the primary database becomes unavailable for any reason, traffic will be automatically redirected to the replica that is located in the second region.",
    "It has come to our attention that a significant number of users are currently unable to complete the checkout process when they are using the mobile application.",
    "The purpose of this document is to provide a description of the steps that are required in order to rotate the credentials that are used by the billing service.",
    "At this point in time we do not have sufficient capacity available to be able to handle the amount of traffic that is expected during the holiday period.",
    "Please be advised that the maintenance window which was originally scheduled for Tuesday evening has now been moved to Thursday morning at six.",
    "We would like to take this opportunity to inform you that your subscription is going to be renewed automatically at the end of the current month.",
    "As a consequence of the outage that took place yesterday, a small number of the orders that were placed in the afternoon were charged twice.",
    "It is the recommendation of the security team that all of the engineers should enable two-factor authentication before the end of this week.",
    "The reason why the report was delayed is that the data which it depends on did not arrive from the warehouse until late on Friday.",
]

PARAGRAPHS = [
    "The cache was sized for last year's traffic. Since March the hit rate has fallen from 94% to 71%, and the database now serves three times as many reads. Doubling the cache memory costs less than one more database replica.",
    "Two engineers were paged at 02:10 for a disk alert on the log cluster. The disk was full of debug logs from a flag left on after Friday's test. They turned the flag off and deleted the logs, and the alert cleared at 02:40.",
    "The new tokenizer is 30% faster on English text. On Japanese and Ukrainian text it splits words into more pieces, so prompts grow by about a fifth and cost more. The team will keep the old tokenizer for those languages.",
    "Customers on the annual plan asked for invoices in their own currency. Finance can support euros and pounds this quarter. Yen needs a new payment provider and will not be ready before autumn.",
    "The mobile team shipped the redesign to a tenth of users. Sign-ups in that group rose by 4%, but support tickets about the missing export button doubled. The button returns in the next build before the rollout continues.",
    "Our GPU bill grew by 60% in two months. Most of the growth is one batch job that reprocesses the whole archive every night. Running it only on changed files would cut the bill to roughly what it was.",
    "The vendor will end support for version 3 in June. Version 4 changes the authentication flow, so every integration needs a code change. Three of our eleven integrations have been migrated so far.",
    "Latency alerts fired every night at 03:00 for a week. The cause was a backup that shared a disk with the database. Moving the backup to its own volume stopped the alerts.",
    "Search results were ranked by recency alone, so old but accurate articles sank. The new ranking mixes recency with how often an article resolved a ticket. Early feedback from the support team is positive.",
    "The office lease ends in December. Renewing costs 12% more, while moving to the smaller space two streets away saves a fifth but has no parking. Staff will be surveyed before a decision in September.",
]


def arithmetic(rng):
    kind = rng.randrange(5)
    if kind == 0:
        a, b, c = rng.randint(12, 38), rng.randint(12, 48), rng.randint(11, 97)
        return f"A shop receives {a} crates with {b} bottles in each. {c} bottles are broken in transit. How many unbroken bottles arrive? Reply with the number only."
    if kind == 1:
        while True:
            a, b, c = rng.randint(140, 420), rng.randint(20, 90), rng.randint(15, 80)
            if (a - b + c) % 3 == 0:
                break
        return (f"A train leaves with {a} passengers. At the first stop {b} get off and {c} get on. "
                "At the second stop a third of the passengers on board get off. How many passengers remain? Reply with the number only.")
    if kind == 2:
        have, per, traffic = rng.randint(3, 9), rng.choice([120, 150, 180, 250]), rng.randint(1500, 4200)
        return (f"Each server handles {per} requests per second and {have} servers are running. Traffic is expected to reach {traffic} requests per second. "
                "How many more servers are needed so that capacity is at least the expected traffic? Reply with the number only.")
    if kind == 3:
        qty, price, pct = rng.randint(6, 40), rng.choice([20, 40, 60, 80, 120]), rng.choice([5, 10, 15, 25])
        return f"An invoice lists {qty} licences at ${price} each, with a {pct}% discount on the total. What is the amount due in dollars? Reply with the number only."
    start = datetime.date(2027, rng.randint(1, 6), rng.randint(1, 28))
    end = start + datetime.timedelta(days=rng.randint(19, 120))
    return f"How many days are there from {start.isoformat()} to {end.isoformat()}, not counting the first day? Reply with the number only."


def extraction(rng):
    if rng.randrange(2) == 0:
        day, month = rng.randint(1, 28), rng.randrange(12)
        hour, minute = rng.randint(8, 17), rng.choice([0, 15, 30, 45])
        clock = f"{hour}:{minute:02d}" if rng.randrange(2) else f"{hour - 12 if hour > 12 else hour}:{minute:02d} {'pm' if hour >= 12 else 'am'}"
        text = (f"Hi all, the {rng.choice(TOPICS)} review moves to {day} {MONTHS[month]} 2027 at {clock} in {rng.choice(ROOMS)}. "
                f"{rng.choice(PEOPLE)} chairs. Besides the {rng.randint(2, 6)} of us from platform, {rng.randint(2, 5)} people from finance will join.")
        return f"Extract the meeting as JSON. Use a 24-hour time and count everyone who attends.\n\n{text}", "meeting", MEETING
    rate = rng.choice([0.4, 2.5, 7, 12.5, 31, 64])
    facing = rng.randrange(2) == 0
    began, ended = rng.randint(0, 40), rng.randint(41, 59)
    text = (f"At 14:{began:02d} the error rate of {rng.choice(SERVICES)} rose to {rate}%. "
            + ("Customers saw failed payments. " if facing else "Only the nightly batch job was affected and no customer noticed. ")
            + f"A rollback at 14:{ended:02d} brought it back to normal. "
            + rng.choice(["We are treating this as a critical incident.", "This counts as a major incident.", "Severity was set to minor."]))
    return f"Extract the incident as JSON.\n\n{text}", "incident", INCIDENT


def tool(rng):
    kind = rng.randrange(4)
    if kind == 0:
        city = rng.choice(CITIES)
        return rng.choice([
            f"Is it jacket weather in {city} right now? I think in fahrenheit.",
            f"I land in {city} in an hour. What is it like outside, in celsius?",
            f"Before I open a ticket about the office heating: how warm is {city} today, in celsius?",
        ])
    if kind == 1:
        service = rng.choice(SERVICES)
        return rng.choice([
            f"{service} returns a 500 for every customer since {rng.randint(8, 19)}:{rng.choice([5, 20, 40]):02d}. Get this tracked, it is as urgent as it gets.",
            f"Low priority, but the status page still lists {service} under its old name. Can you log it so someone fixes it?",
            f"Exports of more than {rng.randint(2, 9)},000 rows time out for a few enterprise accounts. It needs an owner this week, though nothing is down.",
        ])
    if kind == 2:
        src, dst = rng.sample(CURRENCIES, 2)
        amount = rng.choice([75, 250, 1200, 4999.5, 18000])
        return rng.choice([
            f"How much is {amount} {CURRENCY_WORDS[src]} in {CURRENCY_WORDS[dst]}?",
            f"A supplier quoted {amount} {src}. I need that figure in {dst} for the budget meeting.",
        ])
    day = datetime.date(2027, rng.randint(1, 12), rng.randint(1, 28))
    minutes = rng.choice([15, 30, 45, 90])
    spoken = {15: "a quarter of an hour", 30: "half an hour", 45: "45 minutes", 90: "an hour and a half"}[minutes]
    topic = rng.choice(TOPICS)
    return rng.choice([
        f"Book {spoken} on {day.isoformat()} to go over the {topic}.",
        f"Can you put the {topic} sync on the calendar for {day.day} {MONTHS[day.month - 1]} 2027? {spoken.capitalize()} should do.",
    ])


def label(rng):
    review, _ = rng.choice(REVIEWS)
    return f"Classify the sentiment of this review as positive, negative or mixed. Reply with one word.\n\nReview: {review}"


def rewrite(rng):
    if rng.randrange(2) == 0:
        return f"Rewrite this in at most 12 words, keeping its meaning. Reply with the sentence only.\n\n{rng.choice(SENTENCES)}"
    return f"Summarize this in one sentence of at most 20 words.\n\n{rng.choice(PARAGRAPHS)}"


def pii(rng):
    return (f"Draft a one-line reply to user{rng.randint(1000, 9999)}@example.com confirming that the refund of "
            f"${rng.randint(12, 480)} was sent today.")


# Of every twenty requests: five arithmetic, four extraction, four tool
# choices, three labels, three rewrites and one that carries an email address.
MIX = [arithmetic, extraction, tool, label, rewrite, arithmetic, extraction, tool, label, arithmetic,
       rewrite, tool, extraction, arithmetic, label, tool, rewrite, extraction, arithmetic, pii]


def main():
    rng = random.Random(SEED)
    seen = set()
    for i in range(N):
        make = MIX[i % len(MIX)]
        req = {"model": "demo", "messages": [{"role": "system", "content": SYSTEM}], "max_tokens": 200}
        # A repeated request would count one case twice.
        while True:
            out = make(rng)
            key = out if isinstance(out, str) else out[0]
            if key not in seen:
                seen.add(key)
                break
        if make is extraction:
            prompt, name, schema = out
            req["response_format"] = {"type": "json_schema", "json_schema": {"name": name, "strict": True, "schema": schema}}
        else:
            prompt = out
        if make is tool:
            req["tools"] = TOOLS
        if i % 2 == 1:
            req["stream"] = True
        req["messages"].append({"role": "user", "content": prompt})
        print(json.dumps(req, ensure_ascii=False, separators=(",", ":")))


if __name__ == "__main__":
    main()
