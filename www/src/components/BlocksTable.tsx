"use client";
import TimeAgo from "@/components/TimeAgo";
import { formatDifficulty } from "@/lib/formatters";
import { poolConfig, getExpectedReward } from "@/lib/poolConfig";
import { CubeIcon, ExclamationTriangleIcon } from "@heroicons/react/24/outline";
import { useTranslation } from "@/components/I18nProvider";

export type Block = {
  height: number;
  hash: string;
  timestamp: number;
  shares?: number;
  difficulty?: number;
  reward?: string | number;
  uncle?: boolean;
  orphan?: boolean;
};

type BlocksTableProps = {
  blocks: Block[];
  type: "matured" | "immature" | "pending";
};

function VarianceBadge({
  shares,
  difficulty,
}: {
  shares?: number | undefined;
  difficulty?: number | undefined;
}) {
  if (!shares || !difficulty) return <span className="text-gray-500">N/A</span>;

  const variance = (shares / difficulty) * 100;
  let badgeClass = "";
  let icon = null;

  if (variance <= 50) {
    badgeClass = "bg-green-600/20 text-green-400 border-green-600/50";
    icon = "🍀";
  } else if (variance <= 100) {
    badgeClass = "bg-green-900/30 text-green-300 border-green-700/50";
  } else if (variance <= 150) {
    badgeClass = "bg-yellow-900/30 text-yellow-300 border-yellow-700/50";
  } else {
    badgeClass = "bg-red-900/30 text-red-300 border-red-700/50";
  }

  return (
    <span
      className={`inline-flex items-center gap-1 px-2.5 py-1 rounded-md text-sm font-medium ${badgeClass} border`}
    >
      {icon && <span>{icon}</span>}
      {Math.round(variance)}%
    </span>
  );
}

function RewardBadge({
  reward,
  height,
  uncle,
  orphan,
}: {
  reward?: string | number | undefined;
  height: number;
  uncle?: boolean | undefined;
  orphan?: boolean | undefined;
}) {
  if (orphan) return null;
  if (!reward) return <span className="text-gray-500">N/A</span>;

  const rewardAmount = Number(reward) / 1e18;
  const expectedReward = getExpectedReward(height);
  let badgeClass = "";

  if (uncle) {
    badgeClass = "bg-gray-700/50 text-gray-300 border-gray-600/50";
  } else if (rewardAmount >= expectedReward) {
    badgeClass = "bg-green-900/30 text-green-300 border-green-700/50";
  } else {
    badgeClass = "bg-yellow-900/30 text-yellow-300 border-yellow-700/50";
  }

  return (
    <span
      className={`inline-flex items-center px-2.5 py-1 rounded-md text-sm font-medium ${badgeClass} border`}
    >
      {rewardAmount.toFixed(4)} {poolConfig.coin.symbol}
    </span>
  );
}

function OrphanBadge() {
  const { t } = useTranslation();
  return (
    <span className="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-md text-sm font-medium bg-red-900/30 text-red-300 border border-red-700/50">
      <ExclamationTriangleIcon className="w-4 h-4" />
      {t("blocks.orphan")}
    </span>
  );
}

export default function BlocksTable({ blocks, type }: BlocksTableProps) {
  const { t } = useTranslation();

  if (blocks.length === 0) {
    return (
      <div className="text-center py-12">
        <CubeIcon className="w-12 h-12 text-gray-600 mx-auto mb-4" />
        <p className="text-gray-400">{t("common.noData")}</p>
      </div>
    );
  }

  // The table fits the screen without scrolling sideways: below 1024 pixels it leaves out the hash
  // (the height links to the block, and an orphan is marked in the reward's place), and a phone
  // shows the time under the height and the effort under the reward (a pending block's network
  // difficulty under its effort)
  const pending = type === "pending";
  const cell = "px-2 sm:px-4 py-3";
  const head = `${cell} text-left text-xs font-semibold text-gray-400 uppercase tracking-wider`;
  const notOnPhone = "hidden sm:table-cell";
  const effortCol = pending ? "" : notOnPhone;

  return (
    <div className="overflow-x-auto">
      <table className="w-full">
        <thead>
          <tr className="border-b border-gray-700">
            <th className={head}>{t("blocks.height")}</th>
            {!pending && <th className={`hidden lg:table-cell ${head}`}>{t("blocks.hash")}</th>}
            <th className={`${notOnPhone} ${head}`}>{t("blocks.time")}</th>
            {pending && <th className={`${notOnPhone} ${head}`}>{t("stats.networkDifficulty")}</th>}
            <th className={`${effortCol} ${head}`}>{t("blocks.effort")}</th>
            {!pending && <th className={head}>{t("blocks.reward")}</th>}
          </tr>
        </thead>
        <tbody className="divide-y divide-gray-700/50">
          {blocks.map((block, index) => (
            <tr
              key={`${block.height}-${block.hash || block.timestamp}`}
              className={`hover:bg-gray-700/30 transition-colors ${index % 2 === 0 ? "bg-gray-800/30" : "bg-gray-800/10"}`}
            >
              <td className={cell}>
                {poolConfig.links.explorer ? (
                  <a
                    href={`${poolConfig.links.explorer}/block/${block.height}`}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="inline-flex items-center gap-2 text-blue-400 hover:text-blue-300 transition-colors font-mono text-sm sm:text-base"
                  >
                    <CubeIcon className="w-4 h-4" />
                    {block.height.toLocaleString()}
                  </a>
                ) : (
                  <span className="inline-flex items-center gap-2 font-mono text-sm sm:text-base">
                    <CubeIcon className="w-4 h-4 text-gray-400" />
                    {block.height.toLocaleString()}
                  </span>
                )}
                <div className="sm:hidden mt-1 text-xs text-gray-400">
                  <TimeAgo timestamp={block.timestamp} agoOnly />
                </div>
              </td>
              {!pending && (
                <td className={`hidden lg:table-cell ${cell}`}>
                  {block.orphan ? (
                    <OrphanBadge />
                  ) : poolConfig.links.explorer ? (
                    <a
                      href={`${poolConfig.links.explorer}/block/${block.hash}`}
                      className="font-mono text-sm text-gray-400 hover:text-gray-200 transition-colors"
                      target="_blank"
                      rel="noopener noreferrer"
                      title={block.hash}
                    >
                      <span className="hidden xl:inline">{block.hash}</span>
                      <span className="xl:hidden">
                        {block.hash.slice(0, 16)}...{block.hash.slice(-8)}
                      </span>
                    </a>
                  ) : (
                    <span className="font-mono text-sm text-gray-400" title={block.hash}>
                      <span className="hidden xl:inline">{block.hash}</span>
                      <span className="xl:hidden">
                        {block.hash.slice(0, 16)}...{block.hash.slice(-8)}
                      </span>
                    </span>
                  )}
                </td>
              )}
              <td className={`${notOnPhone} ${cell} text-gray-300`}>
                <TimeAgo timestamp={block.timestamp} />
              </td>
              {pending && (
                <td className={`${notOnPhone} ${cell} text-gray-300 font-mono text-sm`}>
                  {formatDifficulty(block.difficulty ?? 0)}
                </td>
              )}
              <td className={`${effortCol} ${cell}`}>
                {block.orphan ? null : (
                  <VarianceBadge shares={block.shares} difficulty={block.difficulty} />
                )}
                {pending && (
                  <div className="sm:hidden mt-1 text-xs text-gray-400">
                    {t("stats.networkDifficulty")}:{" "}
                    <span className="font-mono">{formatDifficulty(block.difficulty ?? 0)}</span>
                  </div>
                )}
              </td>
              {!pending && (
                <td className={cell}>
                  {block.orphan && (
                    <span className="lg:hidden">
                      <OrphanBadge />
                    </span>
                  )}
                  <RewardBadge
                    reward={block.reward}
                    height={block.height}
                    uncle={block.uncle}
                    orphan={block.orphan}
                  />
                  {!block.orphan && (
                    <div className="sm:hidden mt-1">
                      <VarianceBadge shares={block.shares} difficulty={block.difficulty} />
                    </div>
                  )}
                </td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
