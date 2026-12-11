/// <reference types="vite/client" />
import type { CSSProperties } from 'react';
import { Avatar } from '@douyinfe/semi-ui';
import { IconCloud } from '@douyinfe/semi-icons';
import { DRIVER_META, type DriverKey } from '../lib/format';

import aliyundriveIcon from '../assets/providers/aliyundrive.webp';
import azureblobIcon from '../assets/providers/azureblob.svg';
import baidupanIcon from '../assets/providers/baidupan.webp';
import boxIcon from '../assets/providers/box.webp';
import cloud139Icon from '../assets/providers/cloud139.webp';
import cloud189Icon from '../assets/providers/cloud189.webp';
import ctfileIcon from '../assets/providers/ctfile.webp';
import dropboxIcon from '../assets/providers/dropbox.webp';
import gdriveIcon from '../assets/providers/gdrive.svg';
import guangyapanIcon from '../assets/providers/guangyapan.webp';
import huaweidriveIcon from '../assets/providers/huaweidrive.webp';
import iclouddriveIcon from '../assets/providers/icloud.webp';
import megaIcon from '../assets/providers/mega.webp';
import nutstoreIcon from '../assets/providers/nutstore.webp';
import onedriveIcon from '../assets/providers/onedrive.svg';
import pan115Icon from '../assets/providers/pan115.svg';
import pan123Icon from '../assets/providers/pan123.webp';
import pcloudIcon from '../assets/providers/pcloud.webp';
import pikpakIcon from '../assets/providers/pikpak.webp';
import quarkIcon from '../assets/providers/quark.webp';
import s3Icon from '../assets/providers/s3.svg';
import seafileIcon from '../assets/providers/seafile.webp';
import ucIcon from '../assets/providers/uc.webp';
import wopanIcon from '../assets/providers/wopan.webp';
import wpsIcon from '../assets/providers/wps.webp';
import xunleiIcon from '../assets/providers/xunlei.webp';

export interface ProviderIconProps {
  driver: DriverKey;
  vendor?: string;
  size?: 'xs' | 'sm' | 'md' | 'lg'; // 22px | 28px | 34px | 40px container
  framed?: boolean; // default true: restrained Semi Design neutral square frame
}

const SIZE_SPECS: Record<
  NonNullable<ProviderIconProps['size']>,
  { box: number; framedIcon: number; unframedIcon: number; radius: number }
> = {
  xs: { box: 22, framedIcon: 14, unframedIcon: 18, radius: 5 },
  sm: { box: 28, framedIcon: 18, unframedIcon: 22, radius: 6 },
  md: { box: 34, framedIcon: 21, unframedIcon: 26, radius: 7 },
  lg: { box: 40, framedIcon: 25, unframedIcon: 32, radius: 8 },
};

const BRAND_ICON_SRC: Partial<Record<DriverKey, string>> = {
  onedrive: onedriveIcon,
  gdrive: gdriveIcon,
  quark: quarkIcon,
  uc: ucIcon,
  pan123: pan123Icon,
  cloud189: cloud189Icon,
  cloud139: cloud139Icon,
  pan115: pan115Icon,
  aliyundrive: aliyundriveIcon,
  azureblob: azureblobIcon,
  baidupan: baidupanIcon,
  box: boxIcon,
  s3: s3Icon,
  seafile: seafileIcon,
  wopan: wopanIcon,
  ctfile: ctfileIcon,
  huaweidrive: huaweidriveIcon,
  wps: wpsIcon,
  xunlei: xunleiIcon,
  guangyapan: guangyapanIcon,
  pikpak: pikpakIcon,
  dropbox: dropboxIcon,
  mega: megaIcon,
  pcloud: pcloudIcon,
  iclouddrive: iclouddriveIcon,
};

function ProtocolGlyph({
  driver,
  px,
}: {
  driver: 'webdav' | 'sftp' | 'smb';
  px: number;
}): JSX.Element {
  const shared = {
    width: px,
    height: px,
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    strokeWidth: 1.75,
    strokeLinecap: 'round' as const,
    strokeLinejoin: 'round' as const,
    style: { display: 'block', flexShrink: 0 } as CSSProperties,
    'aria-hidden': true as const,
  };

  if (driver === 'sftp') {
    return (
      <svg {...shared}>
        <path
          d="M12 2.75L4.75 5.8v5.45c0 4.65 3.05 8.65 7.25 9.95 4.2-1.3 7.25-5.3 7.25-9.95V5.8L12 2.75z"
          fill="currentColor"
          fillOpacity={0.08}
        />
        <path d="M8.75 10l2.25 2.25-2.25 2.25" />
        <path d="M12.5 14.5h2.75" />
      </svg>
    );
  }

  if (driver === 'smb') {
    return (
      <svg {...shared}>
        <path
          d="M4.25 6.25A1.5 1.5 0 0 1 5.75 4.75h3.6l1.55 1.75h7.35a1.5 1.5 0 0 1 1.5 1.5v5.25a1.5 1.5 0 0 1-1.5 1.5H5.75a1.5 1.5 0 0 1-1.5-1.5v-7z"
          fill="currentColor"
          fillOpacity={0.08}
        />
        <path d="M12 14.75v2.75" />
        <path d="M3.75 19.5h6" />
        <path d="M14.25 19.5h6" />
        <rect
          x="9.75"
          y="17.5"
          width="4.5"
          height="4"
          rx="1"
          fill="currentColor"
          fillOpacity={0.16}
        />
      </svg>
    );
  }

  return (
    <svg {...shared}>
      <circle cx="12" cy="12" r="8.75" fill="currentColor" fillOpacity={0.08} />
      <ellipse cx="12" cy="12" rx="4" ry="8.75" />
      <path d="M3.5 12h17" />
      <path d="M5.2 7.4c2.1.85 4.4 1.3 6.8 1.3s4.7-.45 6.8-1.3" />
      <path d="M5.2 16.6c2.1-.85 4.4-1.3 6.8-1.3s4.7.45 6.8 1.3" />
    </svg>
  );
}

export default function ProviderIcon({
  driver,
  vendor,
  size = 'md',
  framed = true,
}: ProviderIconProps): JSX.Element {
  const spec = SIZE_SPECS[size];
  const iconPx = framed ? spec.framedIcon : spec.unframedIcon;
  const label = DRIVER_META[driver]?.label ?? driver;
  const brandSrc =
    driver === 'webdav' && vendor?.trim().toLowerCase() === 'nutstore'
      ? nutstoreIcon
      : BRAND_ICON_SRC[driver];

  const avatarStyle: CSSProperties = framed
    ? {
        width: spec.box,
        height: spec.box,
        borderRadius: spec.radius,
        backgroundColor: 'var(--semi-color-bg-1)',
        border: '1px solid var(--semi-color-border)',
        boxShadow: '0 1px 2px rgba(0, 0, 0, 0.04)',
        color: 'var(--semi-color-text-1)',
        flexShrink: 0,
      }
    : {
        width: spec.box,
        height: spec.box,
        backgroundColor: 'transparent',
        color: 'var(--semi-color-text-1)',
        flexShrink: 0,
      };

  return (
    <Avatar
      shape="square"
      alt={label}
      className={`fn-provider-icon fn-provider-icon-${size}${framed ? ' fn-provider-icon-framed' : ''}`}
      style={avatarStyle}
    >
      {brandSrc ? (
        <img
          src={brandSrc}
          alt={label}
          width={iconPx}
          height={iconPx}
          loading="lazy"
          decoding="async"
          draggable={false}
          style={{
            width: iconPx,
            height: iconPx,
            objectFit: 'contain',
            borderRadius: Math.round(iconPx * 0.22),
            display: 'block',
            flexShrink: 0,
          }}
        />
      ) : driver === 'webdav' || driver === 'sftp' || driver === 'smb' ? (
        <ProtocolGlyph
          driver={driver}
          px={iconPx}
        />
      ) : (
        <IconCloud size="large" style={{ width: iconPx, height: iconPx }} />
      )}
    </Avatar>
  );
}
