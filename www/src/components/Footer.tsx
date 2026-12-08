"use client";

import { SiGithub, SiDiscord, SiX, SiTelegram } from "react-icons/si";
import { FaBitcoin, FaChartLine, FaSearch } from "react-icons/fa";
import { poolConfig, getLocalizedValue } from "@/lib/poolConfig";
import { useTranslation } from "./I18nProvider";

export default function Footer() {
  const { t, locale } = useTranslation();
  const currentYear = new Date().getFullYear();
  const startYear = poolConfig.company.startYear;
  const yearDisplay = startYear === currentYear ? currentYear : `${startYear}-${currentYear}`;
  const companyName = poolConfig.company.name || getLocalizedValue(poolConfig.pool.name, locale);
  // A phone shows the pool's address shortened (the whole address is in the tooltip), as the whole
  // one is wider than the screen and would make the page scroll sideways
  const poolAddress = poolConfig.pool.address || "";
  const poolAddressText = (
    <>
      <span className="sm:hidden">
        {poolAddress.slice(0, 10)}...{poolAddress.slice(-8)}
      </span>
      <span className="hidden sm:inline">{poolAddress}</span>
    </>
  );

  // Get GitHub repo name from URL
  const getGithubRepoName = (url: string) => {
    const match = url.match(/github\.com\/[^/]+\/([^/]+)/);
    return match ? match[1] : "GitHub";
  };

  return (
    <footer className="bg-gray-900 border-t border-gray-800">
      <div className="container mx-auto px-2 py-2 flex items-center justify-center text-gray-400">
        <div className="space-x-2 text-sm flex items-center flex-wrap justify-center">
          <span>
            &copy; {yearDisplay} {companyName}
          </span>

          {poolConfig.links.github && (
            <>
              <span>|</span>
              <a
                href={poolConfig.links.github}
                target="_blank"
                rel="noopener noreferrer"
                className="hover:text-gray-100 transition-colors inline-flex items-center gap-1 align-middle"
              >
                <SiGithub className="w-4 h-4" />
                <span className="align-middle">{getGithubRepoName(poolConfig.links.github)}</span>
              </a>
            </>
          )}

          {poolConfig.pool.address && (
            <>
              <span>|</span>
              <span className="text-cyan-400">
                {t("footer.pool")} {poolConfig.coin.symbol}:{" "}
                {poolConfig.links.explorer ? (
                  <a
                    href={`${poolConfig.links.explorer}/address/${poolConfig.pool.address}`}
                    target="_blank"
                    rel="noopener noreferrer"
                    title={poolConfig.pool.address}
                    className="font-mono hover:text-cyan-300 transition-colors underline"
                  >
                    {poolAddressText}
                  </a>
                ) : (
                  <span className="font-mono" title={poolConfig.pool.address}>
                    {poolAddressText}
                  </span>
                )}
              </span>
            </>
          )}

          {poolConfig.links.twitter && (
            <>
              <span>|</span>
              <a
                href={poolConfig.links.twitter}
                target="_blank"
                rel="noopener noreferrer"
                className="hover:text-gray-100 transition-colors"
              >
                <SiX className="w-4 h-4" />
              </a>
            </>
          )}

          {poolConfig.links.bitcointalk && (
            <a
              href={poolConfig.links.bitcointalk}
              target="_blank"
              rel="noopener noreferrer"
              className="hover:text-gray-100 transition-colors"
            >
              <FaBitcoin className="w-4 h-4" />
            </a>
          )}

          {poolConfig.links.discord && (
            <a
              href={poolConfig.links.discord}
              target="_blank"
              rel="noopener noreferrer"
              className="hover:text-gray-100 transition-colors"
            >
              <SiDiscord className="w-4 h-4" />
            </a>
          )}

          {poolConfig.links.telegram && (
            <a
              href={poolConfig.links.telegram}
              target="_blank"
              rel="noopener noreferrer"
              className="hover:text-gray-100 transition-colors"
            >
              <SiTelegram className="w-4 h-4" />
            </a>
          )}

          {(poolConfig.links.explorer || poolConfig.links.network) && <span>|</span>}

          {poolConfig.links.explorer && (
            <a
              href={poolConfig.links.explorer}
              target="_blank"
              rel="noopener noreferrer"
              className="hover:text-gray-100 transition-colors inline-flex items-center gap-1"
              title="Explorer"
            >
              <FaSearch className="w-4 h-4" />
            </a>
          )}

          {poolConfig.links.network && (
            <a
              href={poolConfig.links.network}
              target="_blank"
              rel="noopener noreferrer"
              className="hover:text-gray-100 transition-colors inline-flex items-center gap-1"
              title="Network Stats"
            >
              <FaChartLine className="w-4 h-4" />
            </a>
          )}
        </div>
      </div>
    </footer>
  );
}
