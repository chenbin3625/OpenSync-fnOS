import { useQuery } from '@tanstack/react-query';
import { Checkbox, CheckboxGroup, Typography } from '@douyinfe/semi-ui';
import { api, type FileCategory } from '../lib/api';
import { FILE_CATEGORY_IDS } from '../lib/cloudsync';

const { Text } = Typography;

const FALLBACK_LABELS: Record<string, string> = {
  image: '图片',
  video: '视频',
  audio: '音频',
  document: '文档',
  archive: '压缩包',
  online_doc: '云端在线文档',
};

const HINT_LIMIT = 6;

function categoryHint(cat: FileCategory | undefined, custom: string[]): string {
  const exts = [...(cat?.default_extensions ?? []), ...custom];
  if (exts.length === 0) return '';
  const shown = exts.slice(0, HINT_LIMIT).map((e) => `.${e}`).join(', ');
  return exts.length > HINT_LIMIT ? `${shown} 等 ${exts.length} 种` : shown;
}

export function useFileCategories(enabled = true) {
  const categories = useQuery({
    queryKey: ['file-categories'],
    queryFn: api.listFileCategories,
    enabled,
    staleTime: Infinity,
  });
  const settings = useQuery({
    queryKey: ['settings'],
    queryFn: api.getSettings,
    enabled,
  });
  return {
    categories: categories.data ?? [],
    customExtensions: settings.data?.category_extensions ?? {},
  };
}

export interface FileCategoryCheckboxesProps {
  value: string[];
  onChange: (next: string[]) => void;
  enabled?: boolean;
}

/** Multi-select of built-in file categories to exclude, matched by extension case-insensitively. */
export default function FileCategoryCheckboxes({ value, onChange, enabled = true }: FileCategoryCheckboxesProps) {
  const { categories, customExtensions } = useFileCategories(enabled);
  return (
    <>
      <CheckboxGroup
        value={value}
        onChange={(vals) => onChange(FILE_CATEGORY_IDS.filter((id) => (vals as string[]).includes(id)))}
        className="cs-grid-2"
      >
        {FILE_CATEGORY_IDS.map((id) => {
          const cat = categories.find((c) => c.id === id);
          return (
            <Checkbox
              key={id}
              value={id}
              extra={<span className="cs-mono">{categoryHint(cat, customExtensions[id] ?? [])}</span>}
            >
              {cat?.label ?? FALLBACK_LABELS[id]}
            </Checkbox>
          );
        })}
      </CheckboxGroup>
      <Text size="small" type="tertiary">
        按扩展名识别，不区分大小写；可在「全局设置 → 同步与校验」中为类别追加扩展名。排除后不再同步这些文件，已同步的文件保留在两端，不会被删除。
      </Text>
    </>
  );
}
