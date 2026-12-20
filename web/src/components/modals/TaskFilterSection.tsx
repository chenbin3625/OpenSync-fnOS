import { memo } from 'react';
import {
  Checkbox,
  CheckboxGroup,
  Collapse,
  InputNumber,
  Select,
  Space,
  TagInput,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import type { TaskFilterOptions } from '../../lib/api';
import { FILE_TYPE_GROUPS } from '../../lib/cloudsync';
import FileCategoryCheckboxes from '../FileCategoryCheckboxes';
import { TaskFilterTester } from '../TaskCreationOptions';

const { Text } = Typography;

export type FileSizeUnit = 'B' | 'KB' | 'MB' | 'GB';

export const FILE_SIZE_UNIT_FACTORS: Record<FileSizeUnit, number> = {
  B: 1,
  KB: 1024,
  MB: 1024 * 1024,
  GB: 1024 * 1024 * 1024,
};

const FILE_SIZE_UNIT_OPTIONS = (Object.keys(FILE_SIZE_UNIT_FACTORS) as FileSizeUnit[]).map(
  (unit) => ({ value: unit, label: unit }),
);

export function fileSizeFromBytes(
  bytes: number,
  defaultUnit: FileSizeUnit,
): { value: number; unit: FileSizeUnit } {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return { value: 0, unit: defaultUnit };
  }
  const units: FileSizeUnit[] = ['GB', 'MB', 'KB', 'B'];
  for (const unit of units) {
    const factor = FILE_SIZE_UNIT_FACTORS[unit];
    if (bytes >= factor && bytes % factor === 0) {
      return { value: bytes / factor, unit };
    }
  }
  return { value: bytes, unit: 'B' };
}

export function convertFileSizeUnit(value: number, from: FileSizeUnit, to: FileSizeUnit): number {
  if (!Number.isFinite(value) || value <= 0) return 0;
  const bytes = value * FILE_SIZE_UNIT_FACTORS[from];
  const converted = bytes / FILE_SIZE_UNIT_FACTORS[to];
  if (converted === 0) return 0;
  if (converted >= 1) return Number(converted.toFixed(3));
  // Preserve significant digits for sub-unit values so converting e.g. 1 B -> GB never rounds to 0.
  return Number(converted.toPrecision(4));
}

export function normalizeExtensionTag(raw: string): string {
  const clean = raw.trim();
  if (!clean) return '';
  if (clean.startsWith('*.')) return clean;
  if (clean.startsWith('.')) return `*${clean}`;
  if (/^[A-Za-z0-9_+-]+$/.test(clean)) return `*.${clean}`;
  return clean;
}

export interface TaskFilterSectionProps {
  visible: boolean;
  filterOptions: TaskFilterOptions;
  compiledIgnoreRules: string[];
  minFileSize: number;
  minFileSizeUnit: FileSizeUnit;
  maxFileSize: number;
  maxFileSizeUnit: FileSizeUnit;
  excludedCategories: string[];
  excludedTypes: string[];
  customExts: string[];
  advancedPatternsText: string;
  onMinFileSizeChange: (value: number) => void;
  onMinFileSizeUnitChange: (unit: FileSizeUnit) => void;
  onMaxFileSizeChange: (value: number) => void;
  onMaxFileSizeUnitChange: (unit: FileSizeUnit) => void;
  onExcludedCategoriesChange: (next: string[]) => void;
  onExcludedTypesChange: (next: string[]) => void;
  onCustomExtsChange: (next: string[]) => void;
  onAdvancedPatternsTextChange: (next: string) => void;
}

const TaskFilterSection = memo(function TaskFilterSection({
  visible,
  filterOptions,
  compiledIgnoreRules,
  minFileSize,
  minFileSizeUnit,
  maxFileSize,
  maxFileSizeUnit,
  excludedCategories,
  excludedTypes,
  customExts,
  advancedPatternsText,
  onMinFileSizeChange,
  onMinFileSizeUnitChange,
  onMaxFileSizeChange,
  onMaxFileSizeUnitChange,
  onExcludedCategoriesChange,
  onExcludedTypesChange,
  onCustomExtsChange,
  onAdvancedPatternsTextChange,
}: TaskFilterSectionProps) {
  return (
    <>
      <TaskFilterTester options={filterOptions} />
      <div className="cs-field">
        <label className="cs-field-label">单文件最小大小</label>
        <Space spacing={10} wrap>
          <InputNumber
            min={0}
            step={1}
            value={minFileSize}
            onChange={(v) => onMinFileSizeChange(Math.max(0, Number(v) || 0))}
            style={{ width: 160 }}
          />
          <Select
            value={minFileSizeUnit}
            onChange={(v) => onMinFileSizeUnitChange(String(v) as FileSizeUnit)}
            optionList={FILE_SIZE_UNIT_OPTIONS}
            style={{ width: 90 }}
          />
          <Text size="small" type="tertiary">
            0 表示不限制；设为 1 B 可跳过 0B 空文件
          </Text>
        </Space>
      </div>

      <div className="cs-field">
        <label className="cs-field-label">单文件最大限制</label>
        <Space spacing={10} wrap>
          <InputNumber
            min={0}
            step={1}
            value={maxFileSize}
            onChange={(v) => onMaxFileSizeChange(Math.max(0, Number(v) || 0))}
            style={{ width: 160 }}
          />
          <Select
            value={maxFileSizeUnit}
            onChange={(v) => onMaxFileSizeUnitChange(String(v) as FileSizeUnit)}
            optionList={FILE_SIZE_UNIT_OPTIONS}
            style={{ width: 90 }}
          />
          <Text size="small" type="tertiary">
            0 表示不限制，超过此大小的文件将被跳过
          </Text>
        </Space>
      </div>

      <div className="cs-field">
        <label className="cs-field-label">按文件类别排除</label>
        <FileCategoryCheckboxes
          value={excludedCategories}
          onChange={onExcludedCategoriesChange}
          enabled={visible}
        />
      </div>

      <div className="cs-field">
        <label className="cs-field-label">排除系统与缓存文件</label>
        <CheckboxGroup
          value={excludedTypes}
          onChange={(vals) => onExcludedTypesChange(vals as string[])}
          className="cs-grid-2"
        >
          {FILE_TYPE_GROUPS.map((group) => (
            <Checkbox
              key={group.id}
              value={group.id}
              extra={<span className="cs-mono">{group.hint}</span>}
            >
              {group.label}
            </Checkbox>
          ))}
        </CheckboxGroup>
      </div>

      <div className="cs-field">
        <label className="cs-field-label">自定义排除扩展名（输入后按回车添加）</label>
        <TagInput
          value={customExts}
          onChange={(vals) =>
            onCustomExtsChange(Array.from(new Set(vals.map(normalizeExtensionTag).filter(Boolean))))
          }
          placeholder="例如 .iso、.dmg、*.log"
          addOnBlur
          showClear
        />
      </div>

      <Collapse>
        <Collapse.Panel
          header={`高级自定义规则（.gitignore 语法 · 当前共 ${compiledIgnoreRules.length} 条自定义规则${excludedCategories.length > 0 ? ` · 另排除 ${excludedCategories.length} 个文件类别` : ''}）`}
          itemKey="advanced"
        >
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            <TextArea
              rows={4}
              className="cs-mono"
              value={advancedPatternsText}
              onChange={onAdvancedPatternsTextChange}
              placeholder={'每行一条 gitignore 风格规则，例如：\ncache/\n*.part\n!important.tmp'}
            />
            <div>
              <Text size="small" type="tertiary" style={{ display: 'block', marginBottom: 4 }}>
                合并后的自定义忽略规则预览（文件类别规则在服务端合并，排在这些规则之前，可用 ! 规则重新包含个别文件）：
              </Text>
              <pre className="cs-code">
                {compiledIgnoreRules.length > 0 ? compiledIgnoreRules.join('\n') : '(无忽略规则)'}
              </pre>
            </div>
          </div>
        </Collapse.Panel>
      </Collapse>
    </>
  );
});

export default TaskFilterSection;
