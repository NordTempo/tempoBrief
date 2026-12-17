-- A storyline links stories that continue one ongoing story (a rate decision,
-- then the reactions to it). It is named by the id of its oldest story; NULL
-- for a story that stands alone. See docs/pipeline.md#storylines.
ALTER TABLE stories ADD COLUMN storyline INTEGER;
CREATE INDEX stories_storyline ON stories(storyline) WHERE storyline IS NOT NULL;

-- Items from aggregator feeds (Hacker News, Lobsters, a Google News item
-- without a publisher) name the feed, not an outlet.
ALTER TABLE items ADD COLUMN relay INTEGER NOT NULL DEFAULT 0;
