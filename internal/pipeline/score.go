package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/NordTempo/tempoBrief/internal/embed"
	"github.com/NordTempo/tempoBrief/internal/llm"
	"github.com/NordTempo/tempoBrief/internal/settings"
	"github.com/NordTempo/tempoBrief/internal/store"
)

const (
	scoreBatch  = 40
	scoreWindow = 24 * time.Hour
	// Full batches are scored right away; smaller ones at most this often.
	// Each batch is one request: every 45 minutes is 32 a day, which leaves
	// room in a free tier's 50 for full batches, duplicate checks and learning.
	scoreEvery = 45 * time.Minute
	// Reactions older than this no longer shape taste.
	tasteMemory = 180 * 24 * time.Hour
	// Most recent votes shown to the model as examples.
	promptExamples = 12
	// Scored stories at least this similar to a new one are shown to the
	// model as possible duplicates or earlier parts of the same storyline.
	// Low on purpose: in this band embeddings cannot tell the same event from
	// a related one (see docs/pipeline.md), so the model decides. At most
	// sameEventPerStory per story.
	sameEventFloor    = 0.85
	sameEventPerStory = 3
)

// ErrNoInterests stops scoring until the reader has said what they want.
var ErrNoInterests = errors.New("add your interests in Settings to start scoring")

type scoreAnswer struct {
	Stories []struct {
		ID      int64  `json:"id"`
		Score   int    `json:"score" desc:"0 to 10"`
		Summary string `json:"summary"`
		Reason  string `json:"reason"`
		SameAs  int64  `json:"sameAs" desc:"id of an earlier or listed story about the same event, else 0"`
		Follows int64  `json:"follows" desc:"id of an earlier or listed story this one continues with a new development, else 0"`
	} `json:"stories"`
}

// score rates every unscored story from the last day, in batches of
// scoreBatch, holding back a last smaller batch until scoreEvery has passed.
func (p *Pipeline) score(ctx context.Context, s settings.Settings) error {
	if strings.TrimSpace(s.Interests) == "" {
		return ErrNoInterests
	}
	model, err := p.model(s)
	if err != nil {
		return err
	}
	var signals []store.Signal
	if s.Learning.Taste {
		if signals, err = p.DB.Signals(ctx, p.Now().Add(-tasteMemory), 5000, true); err != nil {
			return err
		}
	}
	system, err := p.scoringPrompt(ctx, s)
	if err != nil {
		return err
	}
	for {
		batch, err := p.DB.UnscoredStories(ctx, p.Now().Add(-scoreWindow), scoreBatch)
		if err != nil || len(batch) == 0 {
			return err
		}
		if len(batch) < scoreBatch {
			if p.Now().Sub(p.lastPartial) < p.scoreEvery {
				return nil
			}
			p.lastPartial = p.Now()
		}
		done, err := p.scoreBatch(ctx, model, system, batch, signals, s.Learning.Taste)
		if err != nil {
			return err
		}
		// A batch the model answers nothing for would otherwise loop forever.
		if done == 0 {
			return fmt.Errorf("%s returned no scores for %d stories", model.Name(), len(batch))
		}
	}
}

func (p *Pipeline) scoreBatch(ctx context.Context, model llm.Model, system string, batch []store.Story, signals []store.Signal, useTaste bool) (int, error) {
	vectors, earlier, err := p.sameEventCandidates(ctx, batch)
	if err != nil {
		return 0, err
	}
	lines := make([]string, len(batch))
	for i, st := range batch {
		lines[i] = describe(st)
	}
	prompt := strings.Join(lines, "\n")
	if len(earlier) > 0 {
		prev := make([]string, len(earlier))
		for i, st := range earlier {
			prev[i] = fmt.Sprintf("earlier id=%d | %s | %s", st.ID, st.Title, st.Summary)
		}
		prompt += "\n\nEarlier stories, already scored. Only for sameAs and follows; return no entries for them:\n" + strings.Join(prev, "\n")
	}
	answer, err := llm.Generate[scoreAnswer](ctx, model, system, prompt, "low")
	if err != nil {
		return 0, err
	}
	// The setup checklist reads this to know the provider works.
	p.DB.SetMeta(ctx, "provider_ok", model.Name())
	byID := make(map[int64]store.Story, len(batch))
	for _, st := range batch {
		byID[st.ID] = st
	}
	if !useTaste {
		signals = nil
	}
	var out []store.Scored
	for _, a := range answer.Stories {
		if _, ok := byID[a.ID]; !ok {
			continue
		}
		delete(byID, a.ID)
		llmScore := max(0, min(10, a.Score))
		var t TasteResult
		if v := vectors[a.ID]; v != nil && len(signals) > 0 {
			t = Taste(v, signals)
		}
		sc := store.Scored{
			ID: a.ID, LLMScore: llmScore, Score: FinalScore(llmScore, t),
			Summary: strings.TrimSpace(a.Summary), Reason: strings.TrimSpace(a.Reason),
		}
		if t.Neighbors > 0 {
			sc.Taste, sc.TasteN = &t.Value, t.Neighbors
		}
		out = append(out, sc)
	}
	if err := p.DB.SaveScores(ctx, out); err != nil {
		return 0, err
	}
	merged := p.mergeSameEvent(ctx, answer, batch, earlier)
	p.linkStorylines(ctx, answer, batch, earlier, merged)
	return len(out), nil
}

// sameEventCandidates loads the batch's vectors (the story list query skips
// them) and the scored stories most similar to each, for the sameAs check.
func (p *Pipeline) sameEventCandidates(ctx context.Context, batch []store.Story) (map[int64][]float32, []store.Story, error) {
	open, err := p.DB.Centroids(ctx, p.Now().Add(-storylineWindow))
	if err != nil {
		return nil, nil, err
	}
	vectors := make(map[int64][]float32, len(batch))
	for _, st := range batch {
		vectors[st.ID] = nil
	}
	for _, c := range open {
		if _, ok := vectors[c.StoryID]; ok {
			vectors[c.StoryID] = c.Vector
		}
	}
	type near struct {
		id  int64
		sim float32
	}
	picked := map[int64]bool{}
	var ids []int64
	for _, st := range batch {
		v := vectors[st.ID]
		if v == nil {
			continue
		}
		var best []near
		for _, c := range open {
			if _, inBatch := vectors[c.StoryID]; inBatch {
				continue // the model sees the whole batch anyway
			}
			if sim := embed.Similarity(v, c.Vector); sim >= sameEventFloor {
				best = append(best, near{c.StoryID, sim})
			}
		}
		slices.SortFunc(best, func(a, b near) int { return cmp.Compare(b.sim, a.sim) })
		for _, n := range best[:min(len(best), sameEventPerStory)] {
			if !picked[n.id] {
				picked[n.id] = true
				ids = append(ids, n.id)
			}
		}
	}
	if len(ids) == 0 {
		return vectors, nil, nil
	}
	list, err := p.DB.StoriesByID(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	earlier := list[:0]
	for _, st := range list {
		if st.Score != nil { // unscored ones are in a later batch and get their own check
			earlier = append(earlier, st)
		}
	}
	return vectors, earlier, nil
}

// mergeSameEvent merges stories the model marked as the same event. Each group
// keeps its oldest story (the lowest id), which may be one already shown or
// briefed: a later duplicate of a briefed story is then not briefed again.
// It returns where each merged-away story went.
func (p *Pipeline) mergeSameEvent(ctx context.Context, answer scoreAnswer, batch, earlier []store.Story) map[int64]int64 {
	valid := map[int64]bool{}
	for _, st := range batch {
		valid[st.ID] = true
	}
	for _, st := range earlier {
		valid[st.ID] = true
	}
	var u unionFind
	for _, a := range answer.Stories {
		if a.SameAs != 0 && valid[a.ID] && valid[a.SameAs] {
			u.union(a.ID, a.SameAs)
		}
	}
	merged := map[int64]int64{}
	for keep, drop := range u.groups() {
		if err := p.DB.MergeStories(ctx, keep, drop); err != nil {
			p.Log.Warn("merge same event", "err", err)
			continue
		}
		for _, id := range drop {
			merged[id] = keep
		}
		p.Log.Info("merged same event", "keep", keep, "merged", drop)
	}
	return merged
}

// linkStorylines puts stories the model said continue an earlier one into the
// same storyline, named by its oldest story. Stories already in a storyline
// bring it along, so two storylines a new story bridges become one.
func (p *Pipeline) linkStorylines(ctx context.Context, answer scoreAnswer, batch, earlier []store.Story, merged map[int64]int64) {
	valid := map[int64]bool{}
	storyline := map[int64]int64{}
	var u unionFind
	for _, st := range slices.Concat(batch, earlier) {
		valid[st.ID] = true
		if st.Storyline != 0 {
			storyline[st.ID] = st.Storyline
			u.union(st.ID, st.Storyline)
		}
	}
	// A story merged into another hands its storyline to the one that kept it.
	for drop, keep := range merged {
		if storyline[drop] != 0 {
			u.union(keep, storyline[drop])
		}
	}
	alive := func(id int64) int64 {
		if keep, ok := merged[id]; ok {
			return keep
		}
		return id
	}
	for _, a := range answer.Stories {
		if a.Follows != 0 && valid[a.ID] && valid[a.Follows] {
			u.union(alive(a.ID), alive(a.Follows))
		}
	}
	for root, members := range u.groups() {
		if err := p.DB.JoinStoryline(ctx, root, append(members, root)); err != nil {
			p.Log.Warn("link storyline", "err", err)
		}
	}
}

// unionFind groups ids; each group's root is its smallest id, so chains and
// cycles settle on the oldest story.
type unionFind map[int64]int64

func (u *unionFind) root(id int64) int64 {
	if *u == nil {
		*u = unionFind{}
	}
	if up, ok := (*u)[id]; ok && up != id {
		r := u.root(up)
		(*u)[id] = r
		return r
	}
	return id
}

func (u *unionFind) union(a, b int64) {
	ra, rb := u.root(a), u.root(b)
	if ra != rb {
		(*u)[max(ra, rb)] = min(ra, rb)
	}
}

// groups maps each root to the other members of its group.
func (u *unionFind) groups() map[int64][]int64 {
	out := map[int64][]int64{}
	for id := range *u {
		if r := u.root(id); r != id {
			out[r] = append(out[r], id)
		}
	}
	return out
}

func describe(st store.Story) string {
	snippet := st.Snippet
	if r := []rune(snippet); len(r) > 240 {
		snippet = string(r[:240])
	}
	return fmt.Sprintf("id=%d | %s | %d outlet(s): %s | %s | %s",
		st.ID, st.Topic, len(st.Sources), strings.Join(st.Sources, ", "), st.Title, snippet)
}

// scoringPrompt is rebuilt every run, so edits to interests and the policy
// apply on the next tick.
func (p *Pipeline) scoringPrompt(ctx context.Context, s settings.Settings) (string, error) {
	policy := "(none yet: it is learned from reactions after the first days)"
	if cur, err := p.DB.CurrentPolicy(ctx); err == nil {
		policy = cur.Text
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	signals, err := p.DB.Signals(ctx, p.Now().Add(-tasteMemory), 400, false)
	if err != nil {
		return "", err
	}
	liked, disliked := examples(signals, store.SignalLiked), examples(signals, store.SignalDisliked)
	missed := examples(signals, store.SignalMissed)

	return fmt.Sprintf(`You pick the news one specific reader wants to see. Each user message lists
candidate stories, one per line: id, topic, how many outlets covered it, title,
and an excerpt.

<reader_interests>
%s
</reader_interests>

The editorial policy below was distilled from how this reader actually reacted
to past stories. Where it is more specific than their interests, follow it.

<editorial_policy>
%s
</editorial_policy>

Recent votes, the most direct evidence of taste:

<liked>
%s
</liked>

<disliked>
%s
</disliked>

Stories the reader found elsewhere and reported as missed: they wanted these
and did not get them, so similar stories deserve 7 or more. Their own words
follow "reader:" where given.

<missed>
%s
</missed>

Return one entry per story:
- score, 0 to 10: how much this reader would want to see it today.
  9-10 they would be annoyed to miss it, 7-8 clearly worth their time,
  5-6 mildly interesting, 0-4 skip. Most stories should score 4 or lower.
  Wide coverage across outlets signals importance for general news,
  but it never overrides the reader's interests.
- summary: one plain sentence, at most 25 words, saying concretely what happened.
  Written in %s. No hype.
- reason: at most 10 words, in %s, on why it does or does not fit this reader.
- sameAs: the id of a story that reports the same event as this one, from the
  earlier stories listed after the candidates or from the candidates
  themselves; otherwise 0. The same event means the same incident, release,
  announcement or study, also when written in another language or from
  another angle. A different event on the same topic is not the same.
- follows: when sameAs is 0, the id of a listed story this one continues: a
  new development in the same ongoing story, such as the reactions to a rate
  decision or the next step in one court case; otherwise 0. Only the same
  story, not the same broad topic: two AI model launches do not follow each other.`,
		strings.TrimSpace(s.Interests), policy, liked, disliked, missed, s.Language, s.Language), nil
}

func examples(signals []store.Signal, kind store.SignalKind) string {
	var lines []string
	for _, sg := range signals {
		if sg.Kind == kind {
			line := fmt.Sprintf("- [%s] %s", sg.Topic, sg.Title)
			if sg.Note != "" {
				line += " | reader: " + sg.Note
			}
			lines = append(lines, line)
			if len(lines) == promptExamples {
				break
			}
		}
	}
	if len(lines) == 0 {
		return "(none yet)"
	}
	return strings.Join(lines, "\n")
}
