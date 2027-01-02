/**
 * The largest Markdown file the viewer renders, in bytes; a larger one is only offered as a download. Rendering runs on
 * the main thread, and a hostile file costs far more than a long one: at 512 KiB, unclosed tags blocked headless Chromium
 * for 14 to 39 seconds and a file of many footnotes for 46 seconds. This limit does not bound that.
 */
export const MARKDOWN_FILE_LIMIT = 512 * 1024

export const hasMarkdownName = (name: string) => /\.(md|markdown)$/i.test(name.trim())

/**
 * Whether an attachment is Markdown to show rendered. The server sniffs the type from the content, so a Markdown file is
 * usually text/plain (or text/html, when it starts with a tag): the name says it is Markdown, the type that it is text.
 */
export const isMarkdownFile = (file: { name: string; mime: string }) => hasMarkdownName(file.name) && file.mime.startsWith('text/')
