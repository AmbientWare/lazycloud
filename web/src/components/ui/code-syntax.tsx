import { Fragment, type ReactNode } from "react";

/** How a language's code is colored. */
export type Syntax = {
  /** One group for each of `classes`, then one for words where `wordClass` is given. */
  token: RegExp;
  classes: string[];
  wordClass?: (word: string, after: string) => string | null;
};

export const shellSyntax: Syntax = {
  token: /(#[^\n]*)|("(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*')|(^\s*\$)|(\s-{1,2}[A-Za-z][\w-]*)/gm,
  classes: ["tok-comment", "tok-string", "tok-prompt", "tok-param"],
};

type Token = { className: string | null; value: string };

function tokenize(code: string, { token, classes, wordClass }: Syntax): Token[] {
  const tokens: Token[] = [];
  let cursor = 0;

  for (const match of code.matchAll(token)) {
    if (match.index > cursor) {
      tokens.push({ className: null, value: code.slice(cursor, match.index) });
    }

    const value = match[0];
    const group = match.findIndex((text, index) => index > 0 && text !== undefined);
    const className =
      group > classes.length
        ? (wordClass?.(value, code.slice(match.index + value.length)) ?? null)
        : classes[group - 1];

    tokens.push({ className, value });
    cursor = match.index + value.length;
  }

  if (cursor < code.length) {
    tokens.push({ className: null, value: code.slice(cursor) });
  }
  return tokens;
}

export function highlight(code: string, syntax: Syntax): ReactNode {
  return tokenize(code, syntax).map((token, index) =>
    token.className ? (
      <span className={token.className} key={`${index}-${token.value}`}>
        {token.value}
      </span>
    ) : (
      <Fragment key={`${index}-${token.value}`}>{token.value}</Fragment>
    ),
  );
}
