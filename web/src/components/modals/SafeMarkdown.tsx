import Markdown from 'react-markdown';
import remarkGfm from 'remark-gfm';

export interface SafeMarkdownProps {
  children: string;
}

/** Shared GFM Markdown renderer with raw HTML disabled and safe external link handling. */
export default function SafeMarkdown({ children }: SafeMarkdownProps) {
  return (
    <Markdown
      remarkPlugins={[remarkGfm]}
      skipHtml
      components={{
        a: ({ node: _node, href, ...props }) => (
          <a
            {...props}
            href={href || undefined}
            target={href && !href.startsWith('#') ? '_blank' : undefined}
            rel="noopener noreferrer"
          />
        ),
        table: ({ node: _node, ...props }) => (
          <div className="cs-update-release-notes-table">
            <table {...props} />
          </div>
        ),
      }}
    >
      {children}
    </Markdown>
  );
}
