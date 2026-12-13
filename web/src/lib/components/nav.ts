import type { GuildIconName } from '$lib/tokens';

export interface NavItem {
  readonly id: string;
  readonly href: string;
  readonly label: string;
  readonly icon: GuildIconName;
  readonly primary?: boolean;
  readonly badge?: number;
}
