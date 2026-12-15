package human

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// normalizeQuestions checks a questions request and fills what follows from it: a question without options is a
// free-text question.
func normalizeQuestions(r *QuestionsRequest) error {
	if len(r.Questions) == 0 {
		return errors.New("a questions request takes at least one question")
	}
	if len(r.Questions) > MaxQuestions {
		return fmt.Errorf("at most %d questions", MaxQuestions)
	}
	seen := map[string]bool{}
	for i := range r.Questions {
		q := &r.Questions[i]
		at := fmt.Sprintf("questions[%d]", i)
		if !reQuestionID.MatchString(q.ID) {
			return fmt.Errorf("%s: id is required (letters, digits, '_', '-' or '.', at most 64 characters)", at)
		}
		if seen[q.ID] {
			return fmt.Errorf("%s: duplicate id %q", at, q.ID)
		}
		seen[q.ID] = true
		q.Prompt = strings.TrimSpace(q.Prompt)
		if q.Prompt == "" || utf8.RuneCountInString(q.Prompt) > maxQuestionPrompt {
			return fmt.Errorf("%s (%s): prompt is required (at most %d characters)", at, q.ID, maxQuestionPrompt)
		}
		if len(q.Options) > MaxQuestionOptions {
			return fmt.Errorf("%s (%s): at most %d options", at, q.ID, MaxQuestionOptions)
		}
		for j, o := range q.Options {
			if strings.TrimSpace(o) == "" || utf8.RuneCountInString(o) > maxQuestionOption {
				return fmt.Errorf("%s (%s): option %d is empty or longer than %d characters", at, q.ID, j, maxQuestionOption)
			}
			if slices.Contains(q.Options[:j], o) {
				return fmt.Errorf("%s (%s): duplicate option %q", at, q.ID, o)
			}
		}
		if len(q.Options) == 0 {
			if q.Multi {
				return fmt.Errorf("%s (%s): multi needs options", at, q.ID)
			}
			q.AllowText = true
			if len(q.Default) > 1 {
				return fmt.Errorf("%s (%s): a free-text question takes one default (the prefilled text)", at, q.ID)
			}
			if len(q.Default) == 1 && utf8.RuneCountInString(q.Default[0]) > maxQuestionDefault {
				return fmt.Errorf("%s (%s): the default text is longer than %d characters", at, q.ID, maxQuestionDefault)
			}
			continue
		}
		if q.Multi && len(q.Options) < 2 {
			return fmt.Errorf("%s (%s): multi needs at least two options", at, q.ID)
		}
		if len(q.Default) > 1 && !q.Multi {
			return fmt.Errorf("%s (%s): more than one default needs multi", at, q.ID)
		}
		for _, d := range q.Default {
			if !slices.Contains(q.Options, d) {
				return fmt.Errorf("%s (%s): default %q is not one of the options", at, q.ID, d)
			}
		}
	}
	return nil
}

// validateAnswers checks a questions response against its request: known IDs, choices from the options, one choice
// unless multi, typed text only where it is allowed, and every required question answered.
func validateAnswers(req QuestionsRequest, answers map[string]QuestionAnswer) error {
	byID := make(map[string]QuestionItem, len(req.Questions))
	for _, q := range req.Questions {
		byID[q.ID] = q
	}
	for id := range answers {
		if _, ok := byID[id]; !ok {
			return fmt.Errorf("answers[%q]: no such question", id)
		}
	}
	answered := 0
	for _, q := range req.Questions {
		a := answers[q.ID]
		text := strings.TrimSpace(a.Text)
		if len(a.Text) > maxAnswerText {
			return fmt.Errorf("answers[%q]: text is too long", q.ID)
		}
		if len(a.Choices) > 0 && len(q.Options) == 0 {
			return fmt.Errorf("answers[%q]: %q takes a text answer, not choices", q.ID, q.ID)
		}
		if len(a.Choices) > 1 && !q.Multi {
			return fmt.Errorf("answers[%q]: only one choice is allowed", q.ID)
		}
		for j, c := range a.Choices {
			if !slices.Contains(q.Options, c) {
				return fmt.Errorf("answers[%q]: %q is not one of the options", q.ID, c)
			}
			if slices.Contains(a.Choices[:j], c) {
				return fmt.Errorf("answers[%q]: %q is chosen twice", q.ID, c)
			}
		}
		if text != "" && !q.AllowText {
			return fmt.Errorf("answers[%q]: typed answers are not allowed here; choose from the options", q.ID)
		}
		if len(a.Choices) == 0 && text == "" {
			if q.Required {
				return fmt.Errorf("answers[%q]: the question is required", q.ID)
			}
			continue
		}
		answered++
	}
	if answered == 0 {
		return errors.New("answer at least one question")
	}
	return nil
}

// cleanAnswers drops empty answers and trims typed text, so the stored response holds only what was answered.
func cleanAnswers(req QuestionsRequest, answers map[string]QuestionAnswer) map[string]QuestionAnswer {
	out := make(map[string]QuestionAnswer, len(answers))
	for _, q := range req.Questions {
		a, ok := answers[q.ID]
		if !ok {
			continue
		}
		a.Text = strings.TrimSpace(a.Text)
		if len(a.Choices) == 0 && a.Text == "" {
			continue
		}
		out[q.ID] = a
	}
	return out
}
