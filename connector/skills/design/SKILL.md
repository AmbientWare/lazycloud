---
name: design
description: Design or restyle anything a person sees - a dashboard, a website, a chart, a form, a component, an email. Use before building or changing any frontend, and when reviewing how one looks or reads.
metadata:
  managed-by: lazycloud stack
---

# Design

The look comes from the project. Where it has a theme, a component library
or screens already built, use them and match a neighbouring screen. Your
work is in the layout, the hierarchy, what to leave out and the words.

## Before building

- Read the theme and one screen that already does something similar.
- Use the product's real content: its names, its numbers, its states. No
  placeholder text and no invented metrics.
- Plan the layout first, and change any part you would have produced for
  any product.

## Rules

- **Open with the thing itself.** A page leads with its most useful
  content: the table, the result, the form. A big number over a gradient is
  rarely it.
- **Structure is information.** A border, a label, a badge or a divider is
  there because it tells the reader something. Remove the ones that don't.
- **Few sizes and weights.** If a screen needs a new size to read well, the
  layout is wrong.
- **One bold thing.** One element carries the screen and the rest stay
  quiet. Before finishing, remove one thing.
- **Values come from the theme.** A color, a size or a spacing used in
  three places becomes a token. No one-off values for something the theme
  names.
- **Shared components.** To change how every button or panel looks, change
  the component, not one screen.
- **Color means something.** Keep it for data, state and one accent. The
  same state has the same color everywhere.
- **Motion answers an action.** Opening, expanding and confirming may move.
  Nothing moves on its own, and it all stops under
  `prefers-reduced-motion`.
- **Lines under 80 characters** for text people read.
- **A chart answers one question.** Its title says the answer. Label the
  axes and units, start bars at zero, and color by meaning, not for
  variety.

## Words

- Name things the way the product does, and keep internal names out.
- A button says what happens: "Create invoice", not "Submit". An action
  keeps one name through the flow.
- Sentence case, plain verbs, few words.
- An error says what went wrong and how to fix it. An empty screen says
  what to do next.
- A confirmation for deleting names the exact thing and what is lost.

## Floor

- Works from a phone width up with no sideways scroll.
- Everything works from the keyboard, with visible focus, real buttons and
  real links.
- Text has readable contrast.
- Loading shows a placeholder shaped like the content. A failure shows its
  own message and never a blank page.

## Check

Look at the real page in each state it has: empty, loading, full, error.
Compare it with a neighbouring screen and fix what is off.
