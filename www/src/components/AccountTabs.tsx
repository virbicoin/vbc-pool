"use client";

import { useState } from "react";
import { AccountWorker, AccountPayment } from "@/lib/api";
import { formatHashrate } from "@/lib/formatters";
import { poolConfig, shannonToCoin } from "@/lib/poolConfig";
import { useTranslation } from "./I18nProvider";
import TimeAgo from "./TimeAgo";

type AccountTabsProps = {
  workers: AccountWorker[];
  payments: AccountPayment[];
};

const AccountTabs = ({ workers, payments }: AccountTabsProps) => {
  const [activeTab, setActiveTab] = useState("workers");
  const { t } = useTranslation();

  return (
    <div className="bg-gray-800 rounded-lg border border-gray-700 p-3 sm:p-6">
      <div className="flex space-x-4 border-b border-gray-700 mb-4">
        <button
          className={`px-4 py-2 -mb-px text-sm font-medium border-b-2 focus:outline-none transition-colors duration-150 ${
            activeTab === "workers"
              ? "text-gray-200 hover:text-gray-100 border-green-400"
              : "text-gray-400 border-transparent hover:text-gray-300 hover:border-gray-600"
          }`}
          onClick={() => setActiveTab("workers")}
        >
          {t("miners.workers")}{" "}
          <span className="ml-2 px-2 py-0.5 text-xs font-semibold rounded-full bg-green-900 text-green-200 border border-green-700">
            {workers.length}
          </span>
        </button>
        <button
          className={`px-4 py-2 -mb-px text-sm font-medium border-b-2 focus:outline-none transition-colors duration-150 ${
            activeTab === "payouts"
              ? "text-gray-200 hover:text-gray-100 border-blue-400"
              : "text-gray-400 border-transparent hover:text-gray-300 hover:border-gray-600"
          }`}
          onClick={() => setActiveTab("payouts")}
        >
          {t("nav.payments")}{" "}
          <span className="ml-2 px-2 py-0.5 text-xs font-semibold rounded-full bg-blue-900 text-blue-200 border border-blue-700">
            {payments.length}
          </span>
        </button>
      </div>

      <div className="tab-content">
        {activeTab === "workers" && (
          <div className="tab-pane active">
            {/* A phone shows the last share under the worker's name and leaves out the average and
                the status (an offline worker's row is red, and says so under the hashrate), so that
                the table fits the screen without scrolling sideways */}
            <div className="overflow-x-auto rounded-lg border border-gray-700">
              <table className="w-full">
                <thead className="bg-gray-900">
                  <tr>
                    <th className="px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("worker.name")}
                    </th>
                    <th className="px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("worker.hashrate")}
                    </th>
                    <th className="hidden sm:table-cell px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("worker.avgHashrate")}
                    </th>
                    <th className="hidden sm:table-cell px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("worker.lastShare")}
                    </th>
                    <th className="hidden sm:table-cell px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("worker.status")}
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-gray-700 bg-gray-800">
                  {workers.map((worker) => (
                    <tr
                      key={worker.name}
                      className={
                        worker.offline
                          ? "bg-red-900/50"
                          : "hover:bg-gray-800 transition-colors duration-150"
                      }
                    >
                      <td className="px-2 sm:px-4 py-3 text-gray-200 wrap-anywhere">
                        {worker.name}
                        <div className="sm:hidden mt-1 text-xs text-gray-400">
                          <TimeAgo timestamp={worker.lastBeat} agoOnly />
                        </div>
                      </td>
                      <td className="px-2 sm:px-4 py-3 text-gray-300">
                        {formatHashrate(worker.hr)}
                        {worker.offline && (
                          <div className="sm:hidden mt-1 text-xs text-red-400">
                            {t("common.offline")}
                          </div>
                        )}
                      </td>
                      <td className="hidden sm:table-cell px-2 sm:px-4 py-3 text-gray-300">
                        {formatHashrate(worker.hr2)}
                      </td>
                      <td className="hidden sm:table-cell px-2 sm:px-4 py-3 text-gray-300">
                        <TimeAgo timestamp={worker.lastBeat} />
                      </td>
                      <td className="hidden sm:table-cell px-2 sm:px-4 py-3 text-gray-300">
                        {worker.offline ? (
                          <span className="text-red-400">{t("common.offline")}</span>
                        ) : (
                          <span className="text-green-400">{t("common.online")}</span>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        )}

        {activeTab === "payouts" && (
          <div className="tab-pane active">
            {/* A phone shows the time under the amount and the transaction shortened (the whole
                one is in the tooltip), so that the table fits the screen */}
            <div className="overflow-x-auto rounded-lg border border-gray-700">
              <table className="w-full">
                <thead className="bg-gray-900">
                  <tr>
                    <th className="hidden sm:table-cell px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("payments.time")}
                    </th>
                    <th className="px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("payments.amount")}
                    </th>
                    <th className="px-2 sm:px-4 py-3 text-left text-sm font-medium text-gray-300">
                      {t("payments.txId")}
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-gray-700 bg-gray-800">
                  {payments.map((payout) => {
                    const tx = (
                      <>
                        <span className="hidden sm:inline">
                          {payout.tx.slice(0, 10)}...{payout.tx.slice(-8)}
                        </span>
                        <span className="sm:hidden">
                          {payout.tx.slice(0, 6)}...{payout.tx.slice(-4)}
                        </span>
                      </>
                    );
                    return (
                      <tr
                        key={payout.tx}
                        className="hover:bg-gray-800 transition-colors duration-150"
                      >
                        <td className="hidden sm:table-cell px-2 sm:px-4 py-3 text-gray-300">
                          <TimeAgo timestamp={payout.timestamp} />
                        </td>
                        <td className="px-2 sm:px-4 py-3 text-green-400">
                          {shannonToCoin(payout.amount).toFixed(4)} {poolConfig.coin.symbol}
                          <div className="sm:hidden mt-1 text-xs text-gray-400">
                            <TimeAgo timestamp={payout.timestamp} agoOnly />
                          </div>
                        </td>
                        <td className="px-2 sm:px-4 py-3 font-mono text-sm text-gray-400">
                          {poolConfig.links.explorer ? (
                            <a
                              href={`${poolConfig.links.explorer}/tx/${payout.tx}`}
                              title={payout.tx}
                              className="text-blue-400 hover:text-blue-300 transition-colors"
                              target="_blank"
                              rel="noopener noreferrer"
                            >
                              {tx}
                            </a>
                          ) : (
                            <span title={payout.tx}>{tx}</span>
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </div>
        )}
      </div>
    </div>
  );
};

export default AccountTabs;
