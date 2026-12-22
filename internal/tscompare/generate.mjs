// Writes what the TypeScript Chat SDK makes of a set of inputs to standard
// output, for TestMatchesTypeScript to compare with this module's:
//
//	npm install --no-save chat commonmark.json
//	node generate.mjs > cases.json
import * as sdk from "chat";
import { commonmark } from "commonmark.json";

// Markdown as models and people write it, combined in every pair, since most
// differences between parsers are about what follows what.
const blocks = [
  "Plain text with **bold**, *italic*, ~~struck~~ and `code`.",
  "# Heading with `code`",
  "- one\n- two\n  - nested **bold**\n- three",
  "1. first\n2. second\n\n   with a paragraph",
  "- [ ] todo\n- [x] done",
  "> quoted *text*\n> on two lines",
  "```go\nfunc main() { /* **not bold** */ }\n```",
  "| Name | Count |\n| :--- | ---: |\n| a \\| b | 1 |\n| **c** | 2 |",
  "See [the docs](https://example.com/a_b_(c) \"Title\") or https://example.com/x?y=1&z=2.",
  "![chart](https://example.com/chart.png)",
  "---",
  "snake_case_name, 2 * 3 * 4, a_b_ and **bold**text",
  "Line one  \nline two\\\nline three\nline four",
  "Emoji 👋🏽 and Umlaute äöü, 日本語**太字**です",
  "&amp; &lt;b&gt; <b>html</b> \\*literal\\*",
];
const markdown = [
  ...commonmark.map((c) => c.markdown),
  ...blocks,
  ...blocks.flatMap((a) => blocks.flatMap((b) => [`${a}\n\n${b}`, `${a}\n${b}`])),
];

const author = { userId: "U1", userName: "ann", fullName: "Ann", isBot: false, isMe: false };
const messages = [
  { id: "1", text: "hi", author, metadata: { dateSent: new Date(0), edited: false }, attachments: [] },
  {
    id: "2",
    text: "look",
    author: { ...author, isBot: "unknown", email: "ann@example.com" },
    metadata: { dateSent: new Date(1.7e12), edited: true, editedAt: new Date(1.7e12 + 1) },
    attachments: [{ type: "image", url: "https://example.com/a.png", name: "a.png", mimeType: "image/png", size: 3, width: 1, height: 2 }],
    isMention: true,
    links: [{ url: "https://example.com", title: "T", description: "D" }],
  },
].map((m) => new sdk.Message({ raw: { ts: m.id }, threadId: "slack:C1:1.2", formatted: sdk.parseMarkdown(`**${m.text}**`), ...m }).toJSON());

const { Card, CardText, Image, Fields, Field, Section, Actions, Button, LinkButton, Divider, Table } = sdk;
const cards = [
  Card({ title: "Order", subtitle: "#1234", children: [CardText("Shipped *today*"), Divider(), Fields([Field({ label: "Total", value: "$5" }), Field({ label: "Items", value: "2" })])] }),
  Card({ children: [Section([CardText("Inside", { style: "bold" })]), Image({ url: "https://example.com/a.png", alt: "A" }), Actions([Button({ id: "ok", label: "OK", style: "primary", value: "1" }), LinkButton({ url: "https://example.com", label: "Open" })])] }),
  Card({ title: "Table", children: [Table({ headers: ["Name", "Count"], rows: [["a", "1"], ["b", "2"]] })] }),
];

process.stdout.write(
  JSON.stringify({
    markdown: markdown.map((input) => {
      const tree = sdk.parseMarkdown(input);
      return { input, tree, text: sdk.toPlainText(tree) };
    }),
    messages,
    cards: cards.map((card) => ({ card, text: card.children.map((c) => sdk.cardChildToFallbackText(c) ?? "") })),
    emoji: Object.keys(sdk.DEFAULT_EMOJI_MAP).map((name) => ({
      name,
      slack: sdk.defaultEmojiResolver.toSlack(name),
      unicode: sdk.defaultEmojiResolver.toGChat(name),
    })),
  }),
);
