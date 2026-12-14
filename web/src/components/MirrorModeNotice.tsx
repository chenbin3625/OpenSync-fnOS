import { Banner, Checkbox } from '@douyinfe/semi-ui';

interface MirrorModeNoticeProps {
  upload: boolean;
  localPath: string;
  remotePath: string;
  checked?: boolean;
  onChange?: (checked: boolean) => void;
}

export default function MirrorModeNotice({ upload, localPath, remotePath, checked, onChange }: MirrorModeNoticeProps) {
  const local = `NAS ${localPath.trim() || '（待选择）'}`;
  const remote = `云盘 ${remotePath.trim() || '（待选择）'}`;

  return (
    <Banner
      type={upload && remotePath.trim() === '/' ? 'danger' : 'warning'}
      fullMode={false}
      bordered
      closeIcon={null}
      description={
        <div style={{ display: 'grid', gap: 6, overflowWrap: 'anywhere' }}>
          <div><strong>源目录</strong> {upload ? local : remote}</div>
          <div><strong>目标目录</strong> {upload ? remote : local}</div>
          <div>目标目录中多余的内容会被清理，内容不同的文件会被源文件覆盖。首次同步或更改镜像范围时，如涉及删除或覆盖，须确认执行计划。</div>
          <div>请将目标目录专用于镜像同步，避免其他客户端并发写入。</div>
          {upload && remotePath.trim() === '/' && <strong>当前目标是云端根目录，镜像清理会遍及整个连接范围。</strong>}
          {onChange && (
            <Checkbox checked={checked} onChange={(event) => onChange(Boolean(event.target.checked))}>
              我了解所选目标目录中的内容可能被删除或覆盖
            </Checkbox>
          )}
        </div>
      }
    />
  );
}
