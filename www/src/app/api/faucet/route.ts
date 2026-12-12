import { NextRequest, NextResponse } from "next/server";
import net from "net";
import { isValidEthereumAddress } from "@/lib/formatters";
import poolConfig from "@/lib/poolConfig";

// The visitor's IP as nginx saw it. nginx sets X-Real-IP from the connection, replacing whatever the client sent.
// X-Forwarded-For is not used: its first value is whatever the client wrote.
function getClientIP(request: NextRequest): string | undefined {
  const realIP = request.headers.get("x-real-ip")?.trim();
  return realIP && net.isIP(realIP) ? realIP : undefined;
}

export async function GET() {
  // Return faucet status
  if (!poolConfig.faucet.enabled) {
    return NextResponse.json({ enabled: false });
  }

  // Determine backend URL (use faucet-specific URL if configured, otherwise fall back to api.baseUrl)
  const faucetBackendUrl = poolConfig.faucet.backendUrl || poolConfig.api.baseUrl;

  // Try to get status from backend
  try {
    const backendUrl = `${faucetBackendUrl}/api/faucet`;
    const response = await fetch(backendUrl, {
      method: "GET",
      headers: { "Content-Type": "application/json" },
      next: { revalidate: 60 }, // Cache for 1 minute
    });

    // If backend returns 404, faucet endpoint doesn't exist yet
    if (response.status === 404) {
      return NextResponse.json({
        enabled: false,
        backendNotReady: true,
        amount: poolConfig.faucet.amount,
        symbol: poolConfig.coin.symbol,
        cooldownHours: poolConfig.faucet.cooldownHours,
      });
    }

    if (response.ok) {
      let data;
      try {
        data = await response.json();
      } catch {
        // Invalid JSON response, use frontend config
        return NextResponse.json({
          enabled: poolConfig.faucet.enabled,
          amount: poolConfig.faucet.amount,
          amountFormatted: poolConfig.faucet.amount.toString(),
          symbol: poolConfig.coin.symbol,
          cooldownHours: poolConfig.faucet.cooldownHours,
        });
      }
      // Calculate formatted amount from backend response
      const amountInCoins = data.amount ? data.amount / 1e18 : poolConfig.faucet.amount;
      return NextResponse.json({
        enabled: data.enabled ?? poolConfig.faucet.enabled,
        amount: data.amount || poolConfig.faucet.amount,
        amountFormatted: data.amountFormatted || amountInCoins.toFixed(4),
        symbol: poolConfig.coin.symbol,
        cooldownHours: data.cooldownMinutes
          ? data.cooldownMinutes / 60
          : poolConfig.faucet.cooldownHours,
        cooldownMinutes: data.cooldownMinutes,
        maxDailyPerIP: data.maxDailyPerIP,
        balance: data.balance,
        balanceFormatted: data.balanceFormatted,
        stats: data.stats
          ? {
              totalRequests: data.stats.totalRequests || 0,
              totalSent: data.stats.totalSent || "0",
              totalSentFormatted: data.stats.totalSentFormatted || "0",
              uniqueAddresses: data.stats.uniqueAddresses || 0,
            }
          : undefined,
      });
    }
  } catch {
    // Backend not available, use frontend config
  }

  return NextResponse.json({
    enabled: poolConfig.faucet.enabled,
    amount: poolConfig.faucet.amount,
    symbol: poolConfig.coin.symbol,
    cooldownHours: poolConfig.faucet.cooldownHours,
  });
}

export async function POST(request: NextRequest) {
  // Check if faucet is enabled
  if (!poolConfig.faucet.enabled) {
    return NextResponse.json({ error: "Faucet is currently disabled" }, { status: 503 });
  }

  // Another site's page could otherwise make its visitors ask for coins for the page owner, each from the
  // visitor's own IP. Browsers mark such requests, and a JSON body from another site needs a preflight first.
  if (request.headers.get("sec-fetch-site") === "cross-site") {
    return NextResponse.json(
      { error: "Requests from this site are not accepted" },
      { status: 403 }
    );
  }
  if (
    request.headers.get("content-type")?.split(";")[0].trim().toLowerCase() !== "application/json"
  ) {
    return NextResponse.json({ error: "Send the request as JSON" }, { status: 415 });
  }

  // Parse request body
  let address: unknown;
  try {
    ({ address } = await request.json());
  } catch {
    return NextResponse.json({ error: "Invalid request body" }, { status: 400 });
  }

  // Validate address
  if (typeof address !== "string" || !isValidEthereumAddress(address)) {
    return NextResponse.json(
      { error: "Invalid wallet address format. Must be a valid Ethereum address (0x...)" },
      { status: 400 }
    );
  }

  try {
    // The backend keeps the limits (per IP, per address, per day) and counts by the X-Real-IP passed here.
    const clientIP = getClientIP(request);
    const faucetBackendUrl = poolConfig.faucet.backendUrl || poolConfig.api.baseUrl;
    const backendUrl = `${faucetBackendUrl}/api/faucet`;
    const response = await fetch(backendUrl, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        ...(clientIP ? { "X-Real-IP": clientIP } : {}),
      },
      body: JSON.stringify({ address }),
      signal: AbortSignal.timeout(15_000),
    });

    // Handle 404 - backend faucet not deployed yet
    if (response.status === 404) {
      return NextResponse.json(
        { error: "Faucet service is not yet available. Please check back later." },
        { status: 503 }
      );
    }

    let data;
    try {
      data = await response.json();
    } catch {
      return NextResponse.json({ error: "Invalid response from faucet service" }, { status: 502 });
    }

    if (!response.ok) {
      // Backend returned an error
      return NextResponse.json(
        {
          error: data.error || "Faucet request failed",
          cooldownSeconds: data.cooldownSeconds,
          remainingMs: data.cooldownSeconds ? data.cooldownSeconds * 1000 : undefined,
        },
        { status: response.status }
      );
    }

    // Use backend's formatted message if available
    const amountInCoins = data.amount ? data.amount / 1e18 : poolConfig.faucet.amount;
    return NextResponse.json({
      success: true,
      message:
        data.message ||
        `Successfully sent ${amountInCoins.toFixed(4)} ${poolConfig.coin.symbol} to ${address}`,
      txHash: data.txHash,
      amount: data.amount || poolConfig.faucet.amount,
      amountFormatted: data.amountFormatted || amountInCoins.toFixed(4),
      symbol: poolConfig.coin.symbol,
      remainingRequests: data.remainingRequests,
      nextRequestTime: Date.now() + poolConfig.faucet.cooldownHours * 60 * 60 * 1000,
    });
  } catch (error) {
    console.error("Faucet API error:", error);
    return NextResponse.json(
      { error: "Failed to connect to faucet service. Please try again later." },
      { status: 503 }
    );
  }
}
