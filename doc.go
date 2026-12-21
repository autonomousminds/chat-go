// Package chat builds chat bots that run on many platforms from one code
// base.
//
// A Chat routes events from platform adapters (Slack, Microsoft Teams,
// Google Chat, Discord, WhatsApp and others) to the handlers you register,
// and gives each handler a Thread to reply in. Formatting, cards, reactions,
// streaming and modals are written once and rendered by each adapter in its
// platform's own form. State such as thread subscriptions, locks and
// deduplication lives in a pluggable StateStore, so several instances of a bot
// can run side by side.
//
// chat is a Go port of Vercel's TypeScript Chat SDK
// (https://github.com/vercel/chat) and keeps its wire formats, so the two can
// share a state store.
package chat
