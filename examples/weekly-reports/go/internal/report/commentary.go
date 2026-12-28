package report

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"weekly-reports/internal/openai"
)

const (
	model        = "gpt-6.1-sol"
	instructions = `You write the short commentary at the top of a company's weekly sales report.
The message holds the week's figures, and the reader sees the same figures in a
table under your text. Write two to four plain sentences on what stands out:
what rose, what fell and which products led. Copy every figure you mention
exactly as the table writes it. Do not calculate, round or estimate a number,
and do not guess at causes the figures do not show.`
)

// WriteCommentary has the model describe the figures, and refuses a text that
// states a number they do not hold.
func WriteCommentary(ctx context.Context, apiKey string, figures Figures) (string, error) {
	input := "Week: " + figures.Week.Label() + "\n\n" + figures.Text()
	commentary, err := openai.Ask(ctx, apiKey, model, instructions, input)
	if err != nil {
		return "", err
	}
	if invented := unsupportedNumbers(commentary, input); len(invented) > 0 {
		return "", fmt.Errorf("%s wrote figures the queries did not return: %s", model, strings.Join(invented, ", "))
	}
	return commentary, nil
}

var number = regexp.MustCompile(`\d+(?:,\d{3})*(?:\.\d+)?`)

// unsupportedNumbers are the numbers the commentary states that appear nowhere
// in the figures.
func unsupportedNumbers(commentary, figures string) []string {
	known := number.FindAllString(figures, -1)
	return slices.DeleteFunc(number.FindAllString(commentary, -1), func(stated string) bool {
		return slices.Contains(known, stated)
	})
}
