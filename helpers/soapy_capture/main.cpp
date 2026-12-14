#include <algorithm>
#include <atomic>
#include <cerrno>
#include <cmath>
#include <csignal>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <iostream>
#include <map>
#include <stdexcept>
#include <string>
#include <vector>

#ifdef _WIN32
#include <fcntl.h>
#include <io.h>
#include <windows.h>
#else
#include <dlfcn.h>
#endif

// GP-SDR loads SoapySDR through its stable C ABI. This keeps the stream helper
// architecture-neutral at build time: the app can ship one Universal helper,
// while the user installs the matching Soapy runtime and device module.
struct SoapySDRDevice;
struct SoapySDRStream;
struct SoapySDRKwargs;

namespace {
constexpr int soapyRx = 1;
constexpr int soapyTimeout = -1;
constexpr const char *soapyCS16 = "CS16";
constexpr const char *soapyCS8 = "CS8";
std::atomic<bool> running{true};

void stop(int) { running = false; }

std::map<std::string, std::string> parseOptions(int argc, char **argv) {
    std::map<std::string, std::string> options{
        {"--device", {}}, {"--frequency", {}}, {"--rate", {}}, {"--gain", {}},
        {"--agc", {}}, {"--bandwidth", {}}, {"--ppm", {}}, {"--windows", {}},
    };
    for (int i = 1; i < argc; i += 2) {
        const std::string name = argv[i];
        const auto option = options.find(name);
        if (option == options.end()) throw std::runtime_error("unknown option " + name);
        if (!option->second.empty()) throw std::runtime_error("duplicate option " + name);
        if (i + 1 == argc) throw std::runtime_error("missing value for " + name);
        const std::string value = argv[i + 1];
        if (value.empty() || value.rfind("--", 0) == 0) {
            throw std::runtime_error("missing value for " + name);
        }
        option->second = value;
    }

    for (const char *name : {"--device", "--frequency", "--rate"}) {
        if (options.at(name).empty()) throw std::runtime_error(std::string("missing ") + name);
    }
    const auto &device = options.at("--device");
    if (device.front() == '-' || device.find_first_not_of(" \t\r\n") == std::string::npos) {
        throw std::runtime_error("invalid value for --device");
    }
    return options;
}

double numberOption(const std::map<std::string, std::string> &options, const char *name, double fallback = 0.0) {
    const auto &value = options.at(name);
    if (value.empty()) return fallback;
    const char *start = value.c_str();
    char *end = nullptr;
    errno = 0;
    const double number = std::strtod(start, &end);
    if (end == start || *end != '\0' || errno == ERANGE || !std::isfinite(number)) {
        throw std::runtime_error(std::string("invalid number for ") + name);
    }
    return number;
}

class SoapyAPI {
public:
    using Make = SoapySDRDevice *(*)(const char *);
    using Unmake = int (*)(SoapySDRDevice *);
    using LastError = const char *(*)();
    using ErrorText = const char *(*)(int);
    using SetRate = int (*)(SoapySDRDevice *, int, std::size_t, double);
    using SetFrequency = int (*)(SoapySDRDevice *, int, std::size_t, double, const SoapySDRKwargs *);
    using SetGain = int (*)(SoapySDRDevice *, int, std::size_t, double);
    using SetGainMode = int (*)(SoapySDRDevice *, int, std::size_t, bool);
    using SetBandwidth = int (*)(SoapySDRDevice *, int, std::size_t, double);
    using SetFrequencyCorrection = int (*)(SoapySDRDevice *, int, std::size_t, double);
    using SetupStream = SoapySDRStream *(*)(SoapySDRDevice *, int, const char *, const std::size_t *, std::size_t, const SoapySDRKwargs *);
    using CloseStream = int (*)(SoapySDRDevice *, SoapySDRStream *);
    using StreamMTU = std::size_t (*)(const SoapySDRDevice *, SoapySDRStream *);
    using ActivateStream = int (*)(SoapySDRDevice *, SoapySDRStream *, int, long long, std::size_t);
    using DeactivateStream = int (*)(SoapySDRDevice *, SoapySDRStream *, int, long long);
    using ReadStream = int (*)(SoapySDRDevice *, SoapySDRStream *, void *const *, std::size_t, int *, long long *, long);

    SoapyAPI() {
#ifdef _WIN32
        const char *candidates[] = {"SoapySDR.dll", "libSoapySDR.dll"};
        for (const char *candidate : candidates) {
            handle = LoadLibraryA(candidate);
            if (handle) break;
        }
#elif __APPLE__
        const char *candidates[] = {
            "libSoapySDR.0.8.dylib", "libSoapySDR.dylib",
            "/opt/homebrew/lib/libSoapySDR.0.8.dylib", "/opt/homebrew/lib/libSoapySDR.dylib",
            "/usr/local/lib/libSoapySDR.0.8.dylib", "/usr/local/lib/libSoapySDR.dylib"
        };
        for (const char *candidate : candidates) {
            // Soapy hardware modules are loaded later by libSoapySDR and
            // resolve the C API from the process-wide symbol table.
            handle = dlopen(candidate, RTLD_NOW | RTLD_GLOBAL);
            if (handle) break;
        }
#else
        const char *candidates[] = {"libSoapySDR.so.0.8", "libSoapySDR.so"};
        for (const char *candidate : candidates) {
            handle = dlopen(candidate, RTLD_NOW | RTLD_LOCAL);
            if (handle) break;
        }
#endif
        if (!handle) throw std::runtime_error("SoapySDR runtime is not installed");
        make = symbol<Make>("SoapySDRDevice_makeStrArgs");
        unmake = symbol<Unmake>("SoapySDRDevice_unmake");
        lastError = symbol<LastError>("SoapySDRDevice_lastError");
        errorText = symbol<ErrorText>("SoapySDR_errToStr");
        setRate = symbol<SetRate>("SoapySDRDevice_setSampleRate");
        setFrequency = symbol<SetFrequency>("SoapySDRDevice_setFrequency");
        setGain = symbol<SetGain>("SoapySDRDevice_setGain");
        setGainMode = symbol<SetGainMode>("SoapySDRDevice_setGainMode");
        setBandwidth = symbol<SetBandwidth>("SoapySDRDevice_setBandwidth");
        setFrequencyCorrection = symbol<SetFrequencyCorrection>("SoapySDRDevice_setFrequencyCorrection");
        setupStream = symbol<SetupStream>("SoapySDRDevice_setupStream");
        closeStream = symbol<CloseStream>("SoapySDRDevice_closeStream");
        streamMTU = symbol<StreamMTU>("SoapySDRDevice_getStreamMTU");
        activateStream = symbol<ActivateStream>("SoapySDRDevice_activateStream");
        deactivateStream = symbol<DeactivateStream>("SoapySDRDevice_deactivateStream");
        readStream = symbol<ReadStream>("SoapySDRDevice_readStream");
    }

    ~SoapyAPI() {
#ifdef _WIN32
        if (handle) FreeLibrary(handle);
#else
        if (handle) dlclose(handle);
#endif
    }

    SoapyAPI(const SoapyAPI &) = delete;
    SoapyAPI &operator=(const SoapyAPI &) = delete;

    void check(int status, const std::string &operation) const {
        if (status == 0) return;
        const char *detail = lastError ? lastError() : nullptr;
        if (!detail || !*detail) detail = errorText ? errorText(status) : "unknown error";
        throw std::runtime_error(operation + ": " + detail);
    }

    Make make{};
    Unmake unmake{};
    LastError lastError{};
    ErrorText errorText{};
    SetRate setRate{};
    SetFrequency setFrequency{};
    SetGain setGain{};
    SetGainMode setGainMode{};
    SetBandwidth setBandwidth{};
    SetFrequencyCorrection setFrequencyCorrection{};
    SetupStream setupStream{};
    CloseStream closeStream{};
    StreamMTU streamMTU{};
    ActivateStream activateStream{};
    DeactivateStream deactivateStream{};
    ReadStream readStream{};

private:
#ifdef _WIN32
    HMODULE handle{};
#else
    void *handle{};
#endif

    template <typename T> T symbol(const char *name) {
#ifdef _WIN32
        void *address = reinterpret_cast<void *>(GetProcAddress(handle, name));
#else
        void *address = dlsym(handle, name);
#endif
        if (!address) throw std::runtime_error(std::string("SoapySDR is missing ") + name);
        return reinterpret_cast<T>(address);
    }
};
} // namespace

int main(int argc, char **argv) {
    if (argc == 2 && std::string(argv[1]) == "--version") {
        std::cout << "gpsdr-soapy 5 (receive-only)\n";
        return 0;
    }
    try {
        const auto options = parseOptions(argc, argv);
        const auto &arguments = options.at("--device");
        const double frequency = numberOption(options, "--frequency");
        const double rate = numberOption(options, "--rate");
        const double gain = numberOption(options, "--gain", -1.0);
        const bool agc = numberOption(options, "--agc") != 0.0;
        const double bandwidth = numberOption(options, "--bandwidth");
        const double ppm = numberOption(options, "--ppm");
        if (frequency <= 0.0 || rate <= 0.0) {
            throw std::runtime_error("--frequency and --rate must be positive");
        }
        const bool tezukaCS8Receive = arguments.find("driver=tezuka") != std::string::npos &&
            arguments.find("tezuka_format=CS8") != std::string::npos;
        SoapyAPI api;

        std::signal(SIGINT, stop);
        std::signal(SIGTERM, stop);
#ifdef _WIN32
        _setmode(_fileno(stdout), _O_BINARY);
#endif

        SoapySDRDevice *device = api.make(arguments.c_str());
        if (!device) {
            const char *message = api.lastError();
            throw std::runtime_error(message && *message ? message : "SoapySDR could not open " + arguments);
        }
        SoapySDRStream *stream = nullptr;
        try {
            api.check(api.setRate(device, soapyRx, 0, rate), "set sample rate");
            api.check(api.setFrequency(device, soapyRx, 0, frequency, nullptr), "set frequency");
            api.check(api.setGainMode(device, soapyRx, 0, agc), "set automatic gain");
            if (gain >= 0.0) api.check(api.setGain(device, soapyRx, 0, gain), "set gain");
            if (bandwidth > 0.0) api.check(api.setBandwidth(device, soapyRx, 0, bandwidth), "set filter bandwidth");
            if (ppm != 0.0) api.check(api.setFrequencyCorrection(device, soapyRx, 0, ppm), "set frequency correction");
            // GP-SDR's receive pipeline uses signed 8-bit IQ. Standard Pluto
            // transfers its 12-bit ADC samples in CS16 containers and quantizes
            // here; the explicitly selected Tezuka path transfers CS8 on the
            // wire and must not be scaled down a second time.
            stream = api.setupStream(device, soapyRx, tezukaCS8Receive ? soapyCS8 : soapyCS16, nullptr, 0, nullptr);
            if (!stream) {
                const char *message = api.lastError();
                throw std::runtime_error(message && *message ? message : "SoapySDR did not create a receive stream");
            }
            const bool windows = numberOption(options, "--windows") == 1;
            if (windows && !tezukaCS8Receive) throw std::runtime_error("window mode needs Tezuka CS8");
            if (!windows) api.check(api.activateStream(device, stream, 0, 0, 0), "activate stream");

            const std::size_t mtu = std::max<std::size_t>(1024, api.streamMTU(device, stream));
            std::vector<std::int16_t> iq(mtu * 2);
            std::vector<std::int8_t> bytes(mtu * 2);
            void *buffers[] = {tezukaCS8Receive ? static_cast<void *>(bytes.data()) : static_cast<void *>(iq.data())};
            // Each request starts a fresh RX buffer after tuning. No queue
            // of old samples may be attributed to the next frequency.
            while (windows && running) {
                long long center, remaining;
                if (!(std::cin >> center >> remaining)) break;
                if (center <= 0 || remaining <= 0) throw std::runtime_error("invalid window");
                api.check(api.setFrequency(device, soapyRx, 0, center, nullptr), "retune");
                api.check(api.activateStream(device, stream, 0, 0, 0), "activate window");
                bool settling = true;
                while (running && remaining > 0) {
                    int flags = 0;
                    long long timestamp = 0;
                    int n = api.readStream(device, stream, buffers, mtu, &flags, &timestamp, 1000000);
                    if (n <= 0) throw std::runtime_error("window read failed");
                    if (settling) { settling = false; continue; }
                    const auto take = static_cast<std::size_t>(std::min<long long>(remaining, n));
                    if (std::fwrite(bytes.data(), 2, take, stdout) != take) throw std::runtime_error("window write failed");
                    remaining -= take;
                }
                api.check(api.deactivateStream(device, stream, 0, 0), "end window");
                if (std::fflush(stdout)) throw std::runtime_error("window flush failed");
            }
            while (!windows && running) {
                int flags = 0;
                long long timestamp = 0;
                const int count = api.readStream(device, stream, buffers, mtu, &flags, &timestamp, 500000);
                if (count == soapyTimeout) continue;
                if (count < 0) api.check(count, "read stream");
                if (!tezukaCS8Receive) {
                    for (int i = 0; i < count * 2; ++i) {
                        const int sample = static_cast<int>(iq[static_cast<std::size_t>(i)]) / 16;
                        bytes[static_cast<std::size_t>(i)] = static_cast<std::int8_t>(std::clamp(sample, -128, 127));
                    }
                }
                if (std::fwrite(bytes.data(), 2, static_cast<std::size_t>(count), stdout) != static_cast<std::size_t>(count)) break;
            }
            if (!windows) api.deactivateStream(device, stream, 0, 0);
            api.closeStream(device, stream);
            api.unmake(device);
            return 0;
        } catch (...) {
            if (stream) {
                api.deactivateStream(device, stream, 0, 0);
                api.closeStream(device, stream);
            }
            api.unmake(device);
            throw;
        }
    } catch (const std::exception &error) {
        std::cerr << "gpsdr-soapy: " << error.what() << '\n';
        return 2;
    }
}
