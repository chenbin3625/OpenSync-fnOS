/// <reference types="vite/client" />
import Markdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import { Button, SideSheet } from '@douyinfe/semi-ui';
import decryptDoc from '../../../../docs/RCLONE_CRYPT_DECRYPT.md?raw';
import { useViewport } from '../../lib/useViewport';

const ALERT_LABELS: Record<string, string> = {
  TIP: '提示',
  NOTE: '说明',
  IMPORTANT: '重要',
  WARNING: '警告',
  CAUTION: '注意',
};

// GitHub alert markers (> [!TIP]) are not part of GFM; render them as bold labels.
const DOC_MARKDOWN = decryptDoc.replace(
  /^>\s*\[!(TIP|NOTE|IMPORTANT|WARNING|CAUTION)\]\s*$/gm,
  (_match, kind: string) => `> **${ALERT_LABELS[kind]}**`,
);

export interface DecryptDocSheetProps {
  visible: boolean;
  onClose: () => void;
  zIndex?: number;
}

/** Offline rclone decryption guide bundled from docs/RCLONE_CRYPT_DECRYPT.md. */
export default function DecryptDocSheet({ visible, onClose, zIndex }: DecryptDocSheetProps) {
  const { isMobile } = useViewport();
  return (
    <SideSheet
      visible={visible}
      title="加密数据离线解密说明"
      placement="right"
      width="min(820px, 100vw)"
      className="cs-app-drawer"
      zIndex={zIndex}
      onCancel={onClose}
      bodyStyle={{ paddingTop: isMobile ? 8 : 10 }}
      footer={
        <div className="cs-modal-footer" style={{ justifyContent: 'flex-end' }}>
          <Button type="primary" theme="solid" onClick={onClose}>
            关闭
          </Button>
        </div>
      }
    >
      <div className="cs-update-release-notes">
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
          {DOC_MARKDOWN}
        </Markdown>
      </div>
    </SideSheet>
  );
}
