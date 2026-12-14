import AppKit
import CoreLocation
import Darwin
import WebKit

final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate, WKScriptMessageHandler, CLLocationManagerDelegate {
    private var window: NSWindow!
    private var webView: WKWebView!
    private var serverProcess: Process?
    private var serverPort = 8073
    private let serverToken = UUID().uuidString.replacingOccurrences(of: "-", with: "")
    private let locationManager = CLLocationManager()
    private var locationRequestPending = false
    private var sleepActivity: NSObjectProtocol?

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.regular)
        sleepActivity = ProcessInfo.processInfo.beginActivity(
            options: [.idleSystemSleepDisabled],
            reason: "GP-SDR is monitoring radio activity."
        )
        buildMenus()
        buildWindow()
        locationManager.delegate = self
        locationManager.desiredAccuracy = kCLLocationAccuracyHundredMeters
        serverPort = availableLoopbackPort()
        startBundledServer()
        loadConsole(attempt: 0)
        NSApp.activate(ignoringOtherApps: true)
    }

    func applicationWillTerminate(_ notification: Notification) {
        if let process = serverProcess, process.isRunning {
            process.terminate()
            process.waitUntilExit()
        }
        if let sleepActivity {
            ProcessInfo.processInfo.endActivity(sleepActivity)
            self.sleepActivity = nil
        }
    }

    func windowWillClose(_ notification: Notification) { NSApp.terminate(nil) }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { true }

    private func buildMenus() {
        let main = NSMenu()
        let applicationItem = NSMenuItem()
        let applicationMenu = NSMenu()
        applicationMenu.addItem(withTitle: "About GP-SDR", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        applicationMenu.addItem(.separator())
        applicationMenu.addItem(withTitle: "Quit GP-SDR", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        applicationItem.submenu = applicationMenu
        main.addItem(applicationItem)

        let viewItem = NSMenuItem()
        viewItem.title = "View"
        let viewMenu = NSMenu(title: "View")
        for (title, key, action) in [
            ("Live", "1", #selector(showLive)), ("Tuner", "2", #selector(showTuner)),
            ("Activity", "3", #selector(showActivity)), ("Mapper", "4", #selector(showMapper)),
            ("Profiles", "5", #selector(showProfiles)), ("Decoders", "6", #selector(showDecoders)),
            ("Hardware", "7", #selector(showHardware)), ("Settings", "8", #selector(showSettings))
        ] {
            viewMenu.addItem(withTitle: title, action: action, keyEquivalent: key)
        }
        viewMenu.addItem(.separator())
        viewMenu.addItem(withTitle: "Reload Interface", action: #selector(reloadInterface), keyEquivalent: "r")
        viewItem.submenu = viewMenu
        main.addItem(viewItem)

        let windowItem = NSMenuItem()
        windowItem.title = "Window"
        let windowMenu = NSMenu(title: "Window")
        windowMenu.addItem(withTitle: "Minimize", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        windowMenu.addItem(withTitle: "Zoom", action: #selector(NSWindow.performZoom(_:)), keyEquivalent: "")
        windowItem.submenu = windowMenu
        main.addItem(windowItem)
        NSApp.mainMenu = main
    }

    private func buildWindow() {
        let configuration = WKWebViewConfiguration()
        configuration.websiteDataStore = .default()
        configuration.userContentController.add(self, name: "gpsdrNative")
        configuration.userContentController.addUserScript(WKUserScript(
            source: "window.gpsdrNativeCapabilities=['location','localDatabaseFolder'];",
            injectionTime: .atDocumentStart,
            forMainFrameOnly: true
        ))
        configuration.mediaTypesRequiringUserActionForPlayback = []
        configuration.allowsAirPlayForMediaPlayback = true
        webView = WKWebView(frame: .zero, configuration: configuration)
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.setValue(false, forKey: "drawsBackground")

        window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 1240, height: 820),
            styleMask: [.titled, .closable, .miniaturizable, .resizable],
            backing: .buffered,
            defer: false
        )
        window.title = "GP-SDR"
        window.titlebarAppearsTransparent = false
        window.titleVisibility = .visible
        window.backgroundColor = NSColor(red: 0.043, green: 0.051, blue: 0.063, alpha: 1)
        window.minSize = NSSize(width: 880, height: 620)
        window.contentView = webView
        window.delegate = self
        window.center()
        window.makeKeyAndOrderFront(nil)
    }

    private func startBundledServer() {
        let environmentOverride = ProcessInfo.processInfo.environment["GPSDR_SERVER"]
        let bundled = Bundle.main.resourceURL?.appendingPathComponent("bin/gpsdr-server").path
        guard let executable = environmentOverride ?? bundled,
              FileManager.default.isExecutableFile(atPath: executable) else {
            showFailure("The receiver service is missing from this application bundle.")
            return
        }

        let process = Process()
        process.executableURL = URL(fileURLWithPath: executable)
        process.arguments = ["-listen", "0.0.0.0", "-port", String(serverPort), "-token", serverToken]
        process.standardInput = FileHandle.nullDevice
        var environment = ProcessInfo.processInfo.environment
        if let helperDirectory = Bundle.main.resourceURL?.appendingPathComponent("bin").path {
            environment["GPSDR_HELPERS"] = helperDirectory
        }
        process.environment = environment

        let logDirectory = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!
            .appendingPathComponent("GP-SDR", isDirectory: true)
        try? FileManager.default.createDirectory(at: logDirectory, withIntermediateDirectories: true)
        let logURL = logDirectory.appendingPathComponent("server.log")
        if !FileManager.default.fileExists(atPath: logURL.path) {
            FileManager.default.createFile(atPath: logURL.path, contents: nil)
        }
        if let handle = try? FileHandle(forWritingTo: logURL) {
            _ = try? handle.seekToEnd()
            process.standardOutput = handle
            process.standardError = handle
        }

        do {
            try process.run()
            serverProcess = process
        } catch {
            showFailure("The receiver service could not start: \(error.localizedDescription)")
        }
    }

    private func availableLoopbackPort() -> Int {
        let descriptor = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        guard descriptor >= 0 else { return 8073 }
        defer { Darwin.close(descriptor) }
        var address = sockaddr_in()
        address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        address.sin_family = sa_family_t(AF_INET)
        address.sin_port = 0
        address.sin_addr = in_addr(s_addr: inet_addr("127.0.0.1"))
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(descriptor, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        guard bound == 0 else { return 8073 }
        var length = socklen_t(MemoryLayout<sockaddr_in>.size)
        let named = withUnsafeMutablePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.getsockname(descriptor, $0, &length)
            }
        }
        guard named == 0 else { return 8073 }
        return Int(UInt16(bigEndian: address.sin_port))
    }

    private func loadConsole(attempt: Int) {
		guard let url = URL(string: "http://127.0.0.1:\(serverPort)/?token=\(serverToken)") else { return }
        URLSession.shared.dataTask(with: url) { [weak self] _, response, _ in
            let ready = (response as? HTTPURLResponse)?.statusCode == 200
            DispatchQueue.main.async {
                guard let self else { return }
                if ready {
                    let security = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!.appendingPathComponent("GP-SDR/Security", isDirectory: true)
                    self.webView.loadFileURL(security.appendingPathComponent("bootstrap.html"), allowingReadAccessTo: security)
                } else if attempt < 120 {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.25) { self.loadConsole(attempt: attempt + 1) }
                } else {
                    self.showFailure("GP-SDR could not connect to its local receiver service.")
                }
            }
        }.resume()
    }

    private func showFailure(_ message: String) {
        let html = """
        <html><body style="margin:0;background:#0b0d10;color:#edf1f5;font:14px -apple-system;display:grid;place-items:center;height:100vh">
        <div style="max-width:430px;text-align:center"><h2>GP-SDR</h2><p style="color:#87909c;line-height:1.5">\(message)</p><button onclick="window.webkit.messageHandlers.gpsdrNative.postMessage({action:'retryInterface'})" style="margin-top:12px;padding:9px 16px;border:1px solid #2c3540;border-radius:7px;background:#151a20;color:#edf1f5;font:600 13px -apple-system;cursor:pointer">Retry</button></div>
        </body></html>
        """
        webView?.loadHTMLString(html, baseURL: nil)
    }

    private func show(view: String) {
        webView?.evaluateJavaScript("setView('\(view)')")
    }

    @objc private func showLive() { show(view: "live") }
    @objc private func showTuner() { show(view: "tuner") }
    @objc private func showActivity() { show(view: "activity") }
    @objc private func showMapper() { show(view: "mapper") }
    @objc private func showProfiles() { show(view: "profiles") }
    @objc private func showDecoders() { show(view: "decoders") }
    @objc private func showHardware() { show(view: "hardware") }
    @objc private func showSettings() { show(view: "settings") }
    @objc private func reloadInterface() { loadConsole(attempt: 0) }

    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) {
        guard message.name == "gpsdrNative", let body = message.body as? [String: Any], let action = body["action"] as? String else { return }
        let configured = URL(string: "http://127.0.0.1:\(serverPort)/")!
        let trusted = message.frameInfo.isMainFrame && gpsdrSameOrigin(message.frameInfo.request.url, configured)
        let retry = message.frameInfo.isMainFrame && message.frameInfo.request.url?.absoluteString == "about:blank" && action == "retryInterface"
        guard trusted || retry else { return }
        switch action {
        case "chooseLocalDatabaseFolder":
            chooseLocalDatabaseFolder()
        case "requestLocation":
            requestCurrentLocation()
        case "openLocationSettings":
            openLocationSettings()
        case "retryInterface":
            loadConsole(attempt: 0)
        default:
            break
        }
    }

    private func chooseLocalDatabaseFolder() {
        let panel = NSOpenPanel()
        panel.title = "Choose Local Radio Database Folder"
        panel.prompt = "Choose"
        panel.canChooseDirectories = true
        panel.canChooseFiles = false
        panel.allowsMultipleSelection = false
        panel.canCreateDirectories = true
        guard panel.runModal() == .OK, let path = panel.url?.path,
              let encoded = try? JSONEncoder().encode(path), let json = String(data: encoded, encoding: .utf8) else { return }
        webView.evaluateJavaScript("window.setLocalDatabaseFolder(\(json))")
    }

    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters,
                 initiatedByFrame frame: WKFrameInfo,
                 completionHandler: @escaping ([URL]?) -> Void) {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = parameters.allowsDirectories
        panel.canChooseFiles = true
        panel.allowsMultipleSelection = parameters.allowsMultipleSelection
        panel.beginSheetModal(for: window) { response in
            completionHandler(response == .OK ? panel.urls : nil)
        }
    }

    private func requestCurrentLocation() {
        guard CLLocationManager.locationServicesEnabled() else {
            sendLocationResult(["status": "error", "message": "Location Services are off. Enable them in System Settings.", "settings": true])
            return
        }
        switch locationManager.authorizationStatus {
        case .notDetermined:
            locationRequestPending = true
            locationManager.requestWhenInUseAuthorization()
        case .authorizedAlways:
            locationRequestPending = true
            locationManager.requestLocation()
        case .denied, .restricted:
            sendLocationResult(["status": "error", "message": "Location access is off for GP-SDR. Enable it in System Settings > Privacy & Security > Location Services.", "settings": true])
        @unknown default:
            sendLocationResult(["status": "error", "message": "Location access is unavailable."])
        }
    }

    func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        guard locationRequestPending else { return }
        switch manager.authorizationStatus {
        case .authorizedAlways:
            manager.requestLocation()
        case .denied, .restricted:
            locationRequestPending = false
            sendLocationResult(["status": "error", "message": "Location access is off for GP-SDR. Enable it in System Settings > Privacy & Security > Location Services.", "settings": true])
        case .notDetermined:
            break
        @unknown default:
            locationRequestPending = false
            sendLocationResult(["status": "error", "message": "Location access is unavailable."])
        }
    }

    func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        guard locationRequestPending, let location = locations.last else { return }
        locationRequestPending = false
        sendLocationResult([
            "status": "success",
            "latitude": location.coordinate.latitude,
            "longitude": location.coordinate.longitude,
            "accuracy": location.horizontalAccuracy
        ])
    }

    func locationManager(_ manager: CLLocationManager, didFailWithError error: Error) {
        guard locationRequestPending else { return }
        locationRequestPending = false
        sendLocationResult(["status": "error", "message": "Could not read the current location: \(error.localizedDescription)"])
    }

    private func sendLocationResult(_ result: [String: Any]) {
        guard JSONSerialization.isValidJSONObject(result),
              let data = try? JSONSerialization.data(withJSONObject: result),
              let json = String(data: data, encoding: .utf8) else { return }
        DispatchQueue.main.async { [weak self] in
            self?.webView?.evaluateJavaScript("window.gpsdrNativeLocationResult(\(json))")
        }
    }

    private func openLocationSettings() {
        guard let url = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_LocationServices") else { return }
        NSWorkspace.shared.open(url)
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        let configured = URL(string: "http://127.0.0.1:\(serverPort)/")!
        let bootstrap = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!.appendingPathComponent("GP-SDR/Security/bootstrap.html")
        let allowed = gpsdrAllowedNavigation(navigationAction.request.url, configured, bootstrap)
        if !allowed && navigationAction.navigationType == .linkActivated, let url = navigationAction.request.url,
           ["http", "https"].contains(url.scheme?.lowercased() ?? ""), url.user == nil, url.password == nil { NSWorkspace.shared.open(url) }
        decisionHandler(allowed ? .allow : .cancel)
    }
    func webView(_ webView: WKWebView, decidePolicyFor response: WKNavigationResponse, decisionHandler: @escaping (WKNavigationResponsePolicy) -> Void) {
        let configured = URL(string: "http://127.0.0.1:\(serverPort)/")!
        let bootstrap = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!.appendingPathComponent("GP-SDR/Security/bootstrap.html")
        decisionHandler(gpsdrAllowedNavigation(response.response.url, configured, bootstrap) ? .allow : .cancel)
    }
}

@main
struct GPSDRApplication {
    static func main() {
        let application = NSApplication.shared
        let delegate = AppDelegate()
        application.delegate = delegate
        application.run()
    }
}

private func gpsdrSameOrigin(_ a: URL?, _ b: URL?) -> Bool {
    guard let a, let b, a.user == nil, a.password == nil, b.user == nil, b.password == nil,
      let scheme = a.scheme?.lowercased(), ["http", "https"].contains(scheme), scheme == b.scheme?.lowercased(),
      let host = a.host?.lowercased(), !host.isEmpty, host == b.host?.lowercased() else { return false }
    let port = scheme == "https" ? 443 : 80, x = a.port ?? port, y = b.port ?? port
    return (1...65535).contains(x) && (1...65535).contains(y) && x == y
}
private func gpsdrAllowedNavigation(_ url: URL?, _ configured: URL, _ bootstrap: URL) -> Bool {
    guard let url else { return false }
    return gpsdrSameOrigin(url, configured) || (url.isFileURL && url.query == nil && url.fragment == nil && url.standardizedFileURL == bootstrap.standardizedFileURL) || url.absoluteString == "about:blank"
}
