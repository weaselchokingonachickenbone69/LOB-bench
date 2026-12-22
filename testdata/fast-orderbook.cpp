// Low-latency C++17 price-time priority matching engine for LOB-bench.
// Features:
//   - Non-blocking epoll HTTP/1.1 reactor with persistent keep-alive connections
//     (single-threaded matching avoids mutex contention and stays at 1 PID inside
//     the 50-PID sandbox cap).
//   - Integer-cents price keys (int64_t) with per-level std::list<Order> FIFO queues
//     and hash-indexed iterators for O(1) cancel without scanning price levels.
//   - Full filled-order ID tracking so cancelling an already filled order returns
//     ALREADY_FILLED.
//
// Self-contained: builds with `g++ -O2 -std=c++17 -pthread -o orderbook fast-orderbook.cpp`.

#include <arpa/inet.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <sys/epoll.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <unistd.h>

#include <algorithm>
#include <cctype>
#include <cerrno>
#include <cmath>
#include <csignal>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <deque>
#include <iterator>
#include <list>
#include <map>
#include <string>
#include <string_view>
#include <unordered_map>
#include <unordered_set>

namespace {

constexpr double kEps = 1e-9;
constexpr size_t kMaxRequestBytes = 1u << 20; // 1 MB guard

static inline int64_t toCents(double price) {
    return static_cast<int64_t>(std::llround(price * 100.0));
}

static int setNonBlocking(int fd) {
    int flags = ::fcntl(fd, F_GETFL, 0);
    if (flags < 0) return -1;
    return ::fcntl(fd, F_SETFL, flags | O_NONBLOCK);
}

static int waitEpoll(int epfd, struct epoll_event* events, int maxEvents, int timeoutMs) {
#ifdef SYS_epoll_wait
    // Invoke SYS_epoll_wait directly rather than libc's epoll_wait(), because
    // Alpine musl translates epoll_wait() to SYS_epoll_pwait which is omitted
    // from some seccomp allowlists.
    return static_cast<int>(::syscall(SYS_epoll_wait, epfd, events, maxEvents, timeoutMs));
#else
    return ::epoll_wait(epfd, events, maxEvents, timeoutMs);
#endif
}

// ----- minimal zero-allocation JSON field extractors -----

static std::string_view skipWS(std::string_view s) {
    size_t i = 0;
    while (i < s.size() && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n')) {
        ++i;
    }
    return s.substr(i);
}

static bool findJsonValue(std::string_view body, std::string_view key, std::string_view& outRest) {
    size_t pos = 0;
    while (pos < body.size()) {
        auto q = body.find('"', pos);
        if (q == std::string_view::npos) return false;
        size_t start = q + 1;
        if (start + key.size() >= body.size()) return false;
        if (body.substr(start, key.size()) == key && body[start + key.size()] == '"') {
            bool validBoundary = (q == 0);
            if (!validBoundary) {
                for (size_t k = q; k > 0; --k) {
                    char prev = body[k - 1];
                    if (prev == ' ' || prev == '\t' || prev == '\r' || prev == '\n') continue;
                    validBoundary = (prev == '{' || prev == ',');
                    break;
                }
            }
            if (validBoundary) {
                auto afterKey = skipWS(body.substr(start + key.size() + 1));
                if (!afterKey.empty() && afterKey[0] == ':') {
                    outRest = skipWS(afterKey.substr(1));
                    return true;
                }
            }
        }
        pos = start;
    }
    return false;
}

static std::string_view jsonStr(std::string_view body, std::string_view key) {
    std::string_view rest;
    if (!findJsonValue(body, key, rest)) return {};
    if (rest.empty() || rest[0] != '"') return {};
    rest.remove_prefix(1);
    auto end = rest.find('"');
    if (end == std::string_view::npos) return {};
    return rest.substr(0, end);
}

static double jsonNum(std::string_view body, std::string_view key, double def = 0.0) {
    std::string_view rest;
    if (!findJsonValue(body, key, rest)) return def;
    if (!rest.empty() && rest[0] == '"') {
        rest.remove_prefix(1);
    }
    char buf[64];
    size_t len = 0;
    while (len < sizeof(buf) - 1 && len < rest.size()) {
        char c = rest[len];
        if ((c >= '0' && c <= '9') || c == '.' || c == '-' || c == '+' || c == 'e' || c == 'E') {
            buf[len++] = c;
        } else {
            break;
        }
    }
    if (len == 0) return def;
    buf[len] = '\0';
    char* endPtr = nullptr;
    double v = std::strtod(buf, &endPtr);
    if (endPtr == buf) return def;
    return v;
}

static bool iequals(std::string_view a, std::string_view b) {
    if (a.size() != b.size()) return false;
    for (size_t i = 0; i < a.size(); ++i) {
        if (std::tolower(static_cast<unsigned char>(a[i])) != std::tolower(static_cast<unsigned char>(b[i]))) {
            return false;
        }
    }
    return true;
}

static bool containsIgnoreCase(std::string_view haystack, std::string_view needle) {
    if (needle.empty() || haystack.size() < needle.size()) return false;
    for (size_t i = 0; i + needle.size() <= haystack.size(); ++i) {
        if (iequals(haystack.substr(i, needle.size()), needle)) return true;
    }
    return false;
}

// ----- price-time priority order book -----

struct Order {
    std::string id;
    double qty;
};

using BidMap = std::map<int64_t, std::list<Order>, std::greater<int64_t>>;
using AskMap = std::map<int64_t, std::list<Order>>;

struct OrderLoc {
    bool isBuy;
    int64_t priceCents;
    BidMap::iterator bidIt;
    AskMap::iterator askIt;
    std::list<Order>::iterator ordIt;
};

struct Book {
    BidMap bids; // descending integer cents
    AskMap asks; // ascending integer cents
    std::unordered_map<std::string, OrderLoc> lookup;
    std::unordered_set<std::string> filledOrders;
    std::deque<std::string> filledOrderRing;
    static constexpr size_t kMaxFilledHistory = 100000;

    void recordFilled(std::string id) {
        if (filledOrders.insert(id).second) {
            filledOrderRing.push_back(std::move(id));
            if (filledOrderRing.size() > kMaxFilledHistory) {
                filledOrders.erase(filledOrderRing.front());
                filledOrderRing.pop_front();
            }
        }
    }

    static void formatOrderResponse(std::string_view id, const char* status,
                                    double lastPx, double filled, double remaining,
                                    std::string& out) {
        char buf[512];
        int n = std::snprintf(
            buf, sizeof(buf),
            "{\"order_id\":\"%.*s\",\"status\":\"%s\",\"filled_price\":%.12g,"
            "\"filled_quantity\":%.12g,\"remaining_quantity\":%.12g}",
            static_cast<int>(id.size()), id.data(), status, lastPx, filled, remaining);
        if (n > 0 && static_cast<size_t>(n) < sizeof(buf)) {
            out.assign(buf, static_cast<size_t>(n));
            return;
        }
        out.clear();
        out.reserve(id.size() + 128);
        out.append("{\"order_id\":\"");
        out.append(id);
        out.append("\",\"status\":\"");
        out.append(status);
        out.append("\"");
        char tail[160];
        std::snprintf(tail, sizeof(tail),
                      ",\"filled_price\":%.12g,\"filled_quantity\":%.12g,\"remaining_quantity\":%.12g}",
                      lastPx, filled, remaining);
        out.append(tail);
    }

    template <typename LevelMap>
    void matchOpposite(LevelMap& opp, bool isBuy, bool isLimit, int64_t limitCents,
                       double& remaining, double& filled, int64_t& lastPxCents) {
        while (remaining > kEps && !opp.empty()) {
            auto it = opp.begin();
            if (isLimit) {
                if (isBuy && it->first > limitCents) break;
                if (!isBuy && it->first < limitCents) break;
            }
            auto& q = it->second;
            while (remaining > kEps && !q.empty()) {
                Order& front = q.front();
                double m = std::min(remaining, front.qty);
                filled += m;
                lastPxCents = it->first;
                remaining -= m;
                front.qty -= m;
                if (front.qty <= kEps) {
                    lookup.erase(front.id);
                    recordFilled(std::move(front.id));
                    q.pop_front();
                }
            }
            if (q.empty()) {
                opp.erase(it);
            }
        }
    }

    void handleOrder(std::string_view body, std::string& out) {
        std::string_view idView = jsonStr(body, "order_id");
        std::string_view type = jsonStr(body, "type");
        double price = jsonNum(body, "price");
        double qty = jsonNum(body, "quantity");

        if (qty <= kEps) {
            formatOrderResponse(idView, "REJECTED", 0.0, 0.0, 0.0, out);
            return;
        }

        const bool isLimitBuy = (type == "LIMIT_BUY");
        const bool isLimitSell = (type == "LIMIT_SELL");
        const bool isMarketBuy = (type == "MARKET_BUY");
        const bool isMarketSell = (type == "MARKET_SELL");

        if (!isLimitBuy && !isLimitSell && !isMarketBuy && !isMarketSell) {
            formatOrderResponse(idView, "REJECTED", 0.0, 0.0, qty, out);
            return;
        }

        const bool isBuy = (isLimitBuy || isMarketBuy);
        const bool isLimit = (isLimitBuy || isLimitSell);
        const int64_t priceCents = toCents(price);

        double filled = 0.0;
        double remaining = qty;
        int64_t lastPxCents = 0;

        if (isBuy) {
            matchOpposite(asks, true, isLimit, priceCents, remaining, filled, lastPxCents);
        } else {
            matchOpposite(bids, false, isLimit, priceCents, remaining, filled, lastPxCents);
        }

        if (remaining <= kEps) {
            remaining = 0.0;
        }

        std::string idStr(idView);
        if (isLimit && remaining > 0.0 && lookup.find(idStr) == lookup.end()) {
            if (isBuy) {
                auto [lvlIt, _] = bids.try_emplace(priceCents);
                auto& q = lvlIt->second;
                q.push_back(Order{idStr, remaining});
                lookup.emplace(std::move(idStr), OrderLoc{true, priceCents, lvlIt, AskMap::iterator{}, std::prev(q.end())});
            } else {
                auto [lvlIt, _] = asks.try_emplace(priceCents);
                auto& q = lvlIt->second;
                q.push_back(Order{idStr, remaining});
                lookup.emplace(std::move(idStr), OrderLoc{false, priceCents, BidMap::iterator{}, lvlIt, std::prev(q.end())});
            }
        }

        const char* status = "PENDING";
        if (filled <= kEps && !isLimit) {
            status = "REJECTED";
            lastPxCents = 0;
        } else if (filled <= kEps) {
            status = "PENDING";
            lastPxCents = 0;
        } else if (remaining > 0.0) {
            status = "PARTIAL";
        } else {
            status = "FILLED";
            if (!idView.empty()) {
                recordFilled(std::string(idView));
            }
        }

        double lastPx = static_cast<double>(lastPxCents) / 100.0;
        formatOrderResponse(idView, status, lastPx, filled, remaining, out);
    }

    void handleCancel(std::string_view body, std::string& out) {
        std::string_view idView = jsonStr(body, "order_id");
        std::string idKey(idView);

        const char* status = "NOT_FOUND";
        auto it = lookup.find(idKey);
        if (it != lookup.end()) {
            OrderLoc loc = it->second;
            if (loc.isBuy) {
                auto& q = loc.bidIt->second;
                q.erase(loc.ordIt);
                if (q.empty()) {
                    bids.erase(loc.bidIt);
                }
            } else {
                auto& q = loc.askIt->second;
                q.erase(loc.ordIt);
                if (q.empty()) {
                    asks.erase(loc.askIt);
                }
            }
            lookup.erase(it);
            status = "CANCELLED";
        } else if (filledOrders.find(idKey) != filledOrders.end()) {
            status = "ALREADY_FILLED";
        }

        out.clear();
        out.reserve(idView.size() + 48);
        out.append("{\"order_id\":\"");
        out.append(idView);
        out.append("\",\"status\":\"");
        out.append(status);
        out.append("\"}");
    }

    void reset() {
        bids.clear();
        asks.clear();
        lookup.clear();
        filledOrders.clear();
        filledOrderRing.clear();
    }
};

// ----- HTTP/1.1 persistent connection state -----

struct Conn {
    int fd = -1;
    std::string inBuf;
    std::string outBuf;
    size_t outOff = 0;
    bool wantWrite = false;
    bool closeAfterWrite = false;
};

static Book gBook;
static std::string gScratchPayload;

static void appendResponse(Conn& c, std::string_view payload, bool keepAlive) {
    char hdr[192];
    int n = std::snprintf(
        hdr, sizeof(hdr),
        "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %zu\r\nConnection: %s\r\n\r\n",
        payload.size(), keepAlive ? "keep-alive" : "close");
    if (n > 0) {
        c.outBuf.append(hdr, static_cast<size_t>(n));
    }
    c.outBuf.append(payload.data(), payload.size());
}

static bool processRequests(Conn& c) {
    while (!c.closeAfterWrite) {
        auto hdrEnd = c.inBuf.find("\r\n\r\n");
        if (hdrEnd == std::string::npos) {
            if (c.inBuf.size() > kMaxRequestBytes) {
                return false;
            }
            return true;
        }

        std::string_view hdrBlock(c.inBuf.data(), hdrEnd);
        auto lineEnd = hdrBlock.find("\r\n");
        std::string_view reqLine = (lineEnd == std::string_view::npos) ? hdrBlock : hdrBlock.substr(0, lineEnd);

        auto sp1 = reqLine.find(' ');
        if (sp1 == std::string_view::npos) return false;
        std::string_view method = reqLine.substr(0, sp1);

        auto sp2 = reqLine.find(' ', sp1 + 1);
        std::string_view path;
        std::string_view version;
        if (sp2 == std::string_view::npos) {
            path = reqLine.substr(sp1 + 1);
            version = "HTTP/1.0";
        } else {
            path = reqLine.substr(sp1 + 1, sp2 - sp1 - 1);
            version = reqLine.substr(sp2 + 1);
        }

        // Strip query string if present on path.
        if (auto qPos = path.find('?'); qPos != std::string_view::npos) {
            path = path.substr(0, qPos);
        }

        bool keepAlive = !iequals(version, "HTTP/1.0");
        size_t contentLen = 0;

        if (lineEnd != std::string_view::npos) {
            size_t cur = lineEnd + 2;
            while (cur < hdrBlock.size()) {
                auto next = hdrBlock.find("\r\n", cur);
                std::string_view line = (next == std::string_view::npos)
                                            ? hdrBlock.substr(cur)
                                            : hdrBlock.substr(cur, next - cur);
                auto colon = line.find(':');
                if (colon != std::string_view::npos) {
                    std::string_view name = line.substr(0, colon);
                    std::string_view val = skipWS(line.substr(colon + 1));
                    if (iequals(name, "Content-Length")) {
                        contentLen = std::strtoul(std::string(val).c_str(), nullptr, 10);
                        if (contentLen > kMaxRequestBytes) return false;
                    } else if (iequals(name, "Connection")) {
                        if (containsIgnoreCase(val, "close")) {
                            keepAlive = false;
                        } else if (containsIgnoreCase(val, "keep-alive")) {
                            keepAlive = true;
                        }
                    }
                }
                if (next == std::string_view::npos) break;
                cur = next + 2;
            }
        }

        const size_t bodyStart = hdrEnd + 4;
        const size_t totalLen = bodyStart + contentLen;
        if (c.inBuf.size() < totalLen) {
            return true; // wait for remainder of HTTP body
        }

        std::string_view body(c.inBuf.data() + bodyStart, contentLen);
        if (path == "/health") {
            appendResponse(c, "{\"status\":\"ok\"}", keepAlive);
        } else if (method == "POST" && path == "/order") {
            gBook.handleOrder(body, gScratchPayload);
            appendResponse(c, gScratchPayload, keepAlive);
        } else if (method == "POST" && path == "/cancel") {
            gBook.handleCancel(body, gScratchPayload);
            appendResponse(c, gScratchPayload, keepAlive);
        } else if (method == "POST" && path == "/reset") {
            gBook.reset();
            appendResponse(c, "{\"status\":\"reset\"}", keepAlive);
        } else {
            appendResponse(c, "{\"error\":\"not found\"}", keepAlive);
        }

        if (c.inBuf.size() == totalLen) {
            c.inBuf.clear();
        } else {
            c.inBuf.erase(0, totalLen);
        }

        if (!keepAlive) {
            c.closeAfterWrite = true;
            break;
        }
    }
    return true;
}

static bool flushOut(int epfd, Conn& c) {
    while (c.outOff < c.outBuf.size()) {
        ssize_t n = ::send(c.fd, c.outBuf.data() + c.outOff, c.outBuf.size() - c.outOff, MSG_NOSIGNAL);
        if (n > 0) {
            c.outOff += static_cast<size_t>(n);
        } else if (n < 0 && errno == EINTR) {
            continue;
        } else if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) {
            if (!c.wantWrite) {
                epoll_event ev{};
                ev.events = EPOLLIN | EPOLLOUT;
                ev.data.fd = c.fd;
                ::epoll_ctl(epfd, EPOLL_CTL_MOD, c.fd, &ev);
                c.wantWrite = true;
            }
            return true;
        } else {
            return false;
        }
    }
    c.outBuf.clear();
    c.outOff = 0;
    if (c.closeAfterWrite) {
        return false;
    }
    if (c.wantWrite) {
        epoll_event ev{};
        ev.events = EPOLLIN;
        ev.data.fd = c.fd;
        ::epoll_ctl(epfd, EPOLL_CTL_MOD, c.fd, &ev);
        c.wantWrite = false;
    }
    return true;
}

static void closeConn(int epfd, std::unordered_map<int, Conn>& conns, int fd) {
    ::epoll_ctl(epfd, EPOLL_CTL_DEL, fd, nullptr);
    ::close(fd);
    conns.erase(fd);
}

} // namespace

int main() {
    std::signal(SIGPIPE, SIG_IGN);

    int port = 8080;
    if (const char* p = std::getenv("PORT")) {
        int parsed = std::atoi(p);
        if (parsed > 0 && parsed < 65536) port = parsed;
    }

    int srv = ::socket(AF_INET, SOCK_STREAM, 0);
    if (srv < 0) return 1;

    int opt = 1;
    ::setsockopt(srv, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt));
    if (setNonBlocking(srv) < 0) {
        ::close(srv);
        return 1;
    }

    sockaddr_in addr{};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = INADDR_ANY;
    addr.sin_port = htons(static_cast<uint16_t>(port));
    if (::bind(srv, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) < 0) {
        ::close(srv);
        return 1;
    }
    if (::listen(srv, 1024) < 0) {
        ::close(srv);
        return 1;
    }

    int epfd = ::epoll_create1(EPOLL_CLOEXEC);
    if (epfd < 0) {
        ::close(srv);
        return 1;
    }

    epoll_event listenEv{};
    listenEv.events = EPOLLIN;
    listenEv.data.fd = srv;
    if (::epoll_ctl(epfd, EPOLL_CTL_ADD, srv, &listenEv) < 0) {
        ::close(epfd);
        ::close(srv);
        return 1;
    }

    std::unordered_map<int, Conn> conns;
    conns.reserve(512);
    gBook.lookup.reserve(65536);
    gBook.filledOrders.reserve(65536);

    constexpr int kMaxEvents = 64;
    epoll_event events[kMaxEvents];
    char readBuf[16384];

    for (;;) {
        int n = waitEpoll(epfd, events, kMaxEvents, -1);
        if (n < 0) {
            if (errno == EINTR) continue;
            break;
        }

        for (int i = 0; i < n; ++i) {
            int fd = events[i].data.fd;
            uint32_t evMask = events[i].events;

            if (fd == srv) {
                for (;;) {
                    int cfd = ::accept(srv, nullptr, nullptr);
                    if (cfd < 0) {
                        if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR) break;
                        break;
                    }
                    setNonBlocking(cfd);
                    int nodelay = 1;
                    ::setsockopt(cfd, IPPROTO_TCP, TCP_NODELAY, &nodelay, sizeof(nodelay));

                    epoll_event cev{};
                    cev.events = EPOLLIN;
                    cev.data.fd = cfd;
                    if (::epoll_ctl(epfd, EPOLL_CTL_ADD, cfd, &cev) < 0) {
                        ::close(cfd);
                        continue;
                    }
                    Conn conn;
                    conn.fd = cfd;
                    conns.emplace(cfd, std::move(conn));
                }
                continue;
            }

            auto cit = conns.find(fd);
            if (cit == conns.end()) continue;
            Conn& c = cit->second;

            bool alive = !(evMask & EPOLLERR);
            if (alive && (evMask & EPOLLIN)) {
                for (;;) {
                    ssize_t r = ::recv(fd, readBuf, sizeof(readBuf), 0);
                    if (r > 0) {
                        c.inBuf.append(readBuf, static_cast<size_t>(r));
                        if (!processRequests(c)) {
                            alive = false;
                            break;
                        }
                    } else if (r == 0) {
                        // Peer closed write side; flush any pending output then close.
                        c.closeAfterWrite = true;
                        break;
                    } else if (errno == EINTR) {
                        continue;
                    } else if (errno == EAGAIN || errno == EWOULDBLOCK) {
                        break;
                    } else {
                        alive = false;
                        break;
                    }
                }
            }
            if (alive && !c.outBuf.empty()) {
                if (!flushOut(epfd, c)) {
                    alive = false;
                }
            } else if (alive && (c.closeAfterWrite || (evMask & EPOLLHUP))) {
                alive = false;
            }

            if (!alive) {
                closeConn(epfd, conns, fd);
            }
        }
    }

    ::close(epfd);
    ::close(srv);
    return 0;
}
