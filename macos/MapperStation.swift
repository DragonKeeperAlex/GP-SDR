import SwiftUI
import AppKit

private let home = FileManager.default.homeDirectoryForCurrentUser
private let root = home.appendingPathComponent("GP-SDR-runtime/mapper-trial-1214")
private let launcher = home.appendingPathComponent("Desktop/GP-SDR Mapper.command")
private let security = root.appendingPathComponent("security")

struct Radio: Decodable, Identifiable {
    let id, kind, name: String
    let connected: Bool
}
struct Scan: Decodable, Identifiable {
    struct Config: Decodable {
        let deviceID: String
        let scanStrategy: String?
        let timedFT8: Bool?
        let ranges: [Band]?
    }
    struct Band: Decodable {
        let startHz, endHz, stepHz: Double
        var label: String {
            let start = mhz(startHz)
            return startHz == endHz ? start : start + "–" + mhz(endHz)
        }
    }
    struct Progress: Decodable {
        let passesCompleted, checksCompleted: Int
        let hostRevisitSeconds: Double?
        let currentLabel, receiverWarning: String?
        let streamResets: Int?
        struct Coverage: Decodable { let sampleRateHz: Int? }
        let captureCoverage: Coverage?
    }
    let id, name, state: String
    let config: Config
    let progress: Progress
    let lastError: String?
    var active: Bool { state == "running" || state == "stopping" }
    var mode: String {
        switch config.scanStrategy {
        case "fast": return "Fast discovery"
        case "hold": return "Hold on signal"
        default: return config.timedFT8 == true ? "Timed FT8" : "Identify and record"
        }
    }
}
func mhz(_ hz: Double) -> String {
    String(format: "%.6f", hz / 1e6).replacingOccurrences(of: "\\.?0+$", with: "", options: .regularExpression)
}
struct Signal: Decodable, Identifiable {
    let id: String
    let frequencyHz, strongestDBFS: Double
    let hits, checks: Int
    let name, protocolName, modulation, lastSeen, detectionEvidence, analysisSummary: String?
    let identificationVerified: Bool
    let signalHint: String?
    var label: String {
        for item in [name,protocolName,signalHint,modulation] {
            if let item, !item.isEmpty { return item }
        }
        return "Unknown"
    }
}
struct Results: Decodable {
    let records: [Signal]
    let matched: Int
}
struct StationError: LocalizedError {
    let text: String
    var errorDescription: String? { text }
}
final class LocalOnly: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) { completionHandler(nil) }
}
@MainActor final class Station: ObservableObject {
    @Published var jobs: [Scan] = []
    @Published var radios: [Radio] = []
    @Published var results = Results(records: [], matched: 0)
    @Published var selected: String?
    @Published var error = ""
    @Published var online = false
    @Published var busy = false
    @Published var search = ""
    private var loading = false
    private let session = URLSession(configuration: .ephemeral, delegate: LocalOnly(), delegateQueue: nil)
    var scan: Scan? { jobs.first { $0.id == selected } }

    func request(_ path: String, query: [URLQueryItem] = [], body: [String:Any]? = nil) async throws -> Data {
        var endpoint = URLComponents(string: "http://127.0.0.1:8076/api/" + path)!
        if !query.isEmpty { endpoint.queryItems = query }
        var req = URLRequest(url: endpoint.url!, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 8)
        let token = try String(contentsOf: security.appendingPathComponent("local-token"), encoding: .utf8)
        req.setValue(token.trimmingCharacters(in: .whitespacesAndNewlines), forHTTPHeaderField: "X-GP-SDR-Local-Token")
        if let body {
            req.httpMethod = "POST"
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let (data,response) = try await session.data(for: req)
        guard let http = response as? HTTPURLResponse, (200...299).contains(http.statusCode) else {
            let info = try? JSONSerialization.jsonObject(with:data) as? [String:Any]
            throw StationError(text: info?["message"] as? String ?? "Station request failed")
        }
        return data
    }
    func refresh() async {
        guard !loading else { return }
        loading = true
        defer { loading = false }
        do {
            let decoder = JSONDecoder()
            let list = try decoder.decode([Scan]?.self, from: await request("mapper/jobs")) ?? []
            if !online || radios.isEmpty {
                radios = try decoder.decode([Radio].self, from: await request("devices")).filter { $0.connected }
            }
            jobs = list
            if selected == nil || scan == nil { selected = list.first(where: { $0.active })?.id ?? list.first?.id }
            let id = selected
            var params = ["state":"hits","sort":"recent","limit":"150","job":id ?? ""]
            if !search.isEmpty { params["search"] = search }
            let page = try decoder.decode(Results.self, from: await request("mapper/records",query:params.map{ URLQueryItem(name:$0.key,value:$0.value) }))
            if id == selected { results = page }
            online = true
            if !busy && error.hasPrefix("Station unavailable") { error = "" }
        } catch is CancellationError {
        } catch {
            if !Task.isCancelled {
                online = false
                self.error = "Station unavailable · " + String(describing:error)
            }
        }
    }
    func toggle(_ job: Scan) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            error = ""
            _ = try await request("mapper/jobs/" + (job.active ? "stop" : "start"),body:["id":job.id])
            await refresh()
        } catch { self.error = error.localizedDescription }
    }
}

struct NewScan: View {
    @ObservedObject var station: Station
    @Environment(\.dismiss) var dismiss
    @State var name = ""
    @State var bands = ""
    @State var radio = ""
    @State var strategy = "fast"
    @State var decoder = ""
    @State var step = "12.5"
    @State var dwell = "40"
    @State var hold = 15
    @State var message = ""
    @State var saving = false
    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("New scan list").font(.title2.bold())
            TextField("List name",text:$name)
            Picker("Receiver",selection:$radio) {
                ForEach(station.radios) { Text($0.name).tag($0.id) }
            }
            Picker("Mode",selection:$strategy) {
                Text("Fast discovery").tag("fast")
                Text("Hold on signal").tag("hold")
                Text("Identify and record").tag("")
            }.onChange(of:strategy) { if $0 == "" && (Int(dwell) ?? 0)<100 { dwell="250" } }
            if strategy.isEmpty {
                Picker("Decoder",selection:$decoder) {
                    Text("Automatic").tag("")
                    Text("P25 Phase 1 · conventional").tag("p25p1")
                    Text("P25 Phase 2 · frame check").tag("p25p2")
                    Text("Digital voice · DSD-FME").tag("dsd-fme")
                    Text("DMR").tag("dmr")
                    Text("APRS · Dire Wolf").tag("direwolf")
                    Text("FT8 · timed HackRF").tag("ft8")
                }.onChange(of:decoder) { _ in dwell="2500" }
                if decoder.hasPrefix("p25") { Text("Channel check only. Trunk following requires a separate session.").font(.caption) }
            }
            if strategy=="hold" { Stepper("Maximum hold · "+String(hold)+" seconds",value:$hold,in:1...300) }
            Text("MHz · one range or channel per line").font(.headline)
            TextEditor(text:$bands).font(.body.monospaced()).frame(height:90).border(.secondary.opacity(0.4))
            Text("Examples   144-148    420-450    146.52").foregroundStyle(.secondary)
            HStack {
                Text("Step · kHz")
                TextField("12.5", text:$step)
                Text("Dwell · ms")
                TextField("40", text:$dwell)
            }
            if !message.isEmpty { Text(message).foregroundStyle(.orange) }
            HStack {
                Spacer()
                Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction).disabled(saving)
                Button("Save list") { Task { await save() } }.keyboardShortcut(.defaultAction).disabled(saving)
            }
        }.padding(24).frame(width:470).onAppear { radio=station.radios.first?.id ?? "" }
    }
    func save() async {
        guard !name.trimmingCharacters(in:.whitespaces).isEmpty, !radio.isEmpty, !bands.isEmpty,
              let spacing=Double(step), spacing>0, spacing.isFinite, let ms=Int(dwell) else {
            message="Enter a list name, receiver, frequencies, step and dwell."; return
        }
        var ranges = [[String:Double]]()
        for line in bands.split(whereSeparator: { $0.isNewline }) {
            let parts = line.replacingOccurrences(of:"–",with:"-").components(separatedBy:"-").map { $0.trimmingCharacters(in:.whitespaces) }
            guard parts.count<=2, let lo=Double(parts.first!), let hi=Double(parts.last!), lo>0, hi>=lo, hi<=100000 else {
                message="Check the range " + String(line); return
            }
            ranges.append(["startHz":lo*1e6,"endHz":hi*1e6,"stepHz":spacing*1000])
        }
        let config:[String:Any]=["mode":"discovery","deviceID":radio,"ranges":ranges,"scanStrategy":strategy,
            "dwellMilliseconds":ms,"maxHoldSeconds":hold,"analysisPolicy":"live","capturePolicy":"channel",
            "rejectedIQPolicy":"quarantine","concurrentChannels":strategy.isEmpty ? 128 : 4096]
        var settings=config
        if strategy.isEmpty {
            if decoder=="ft8" { settings["timedFT8"]=true }
            else { settings["preferredDecoder"]=decoder }
        }
        let payload:[String:Any]=["name":name,"config":settings]
        saving=true
        defer { saving=false }
        do {
            _ = try await station.request("mapper/plans/preview",body:payload)
            let job = try JSONDecoder().decode(Scan.self,from:await station.request("mapper/jobs",body:payload))
            station.selected=job.id
            await station.refresh()
            dismiss()
        } catch { message=error.localizedDescription }
    }
}

struct P25Session: Decodable {
    struct Health: Decodable {
        let system, state: String
        let losses, recoveries, frequencyChanges: Int
        let lastLockedHz, lastRecoverySeconds: Double?
        let lastDecodedAt: String?
    }
    struct Receiver: Decodable {
        let name, system, state: String
        let streamIndex: Int
        let frequencyHz: Double?
        let talkgroupID, tdmaSlot: Int?
    }
    let engine, state, note: String
    let audioState: String?
    let audioFrames: Int?
    let controlHealth: [Health]?
    let receivers: [Receiver]?
}

struct P25Panel: View {
    let station: Station
    @State private var session: P25Session?
    @State private var unavailable = false

    var body: some View {
        ScrollView {
            VStack(alignment:.leading,spacing:10) {
                Text("P25 trunking session").font(.headline)
                if unavailable {
                    Text("Session status unavailable").foregroundStyle(.orange)
                } else if let s = session {
                    Text(s.engine + " · " + s.state).bold()
                    Text(s.note).foregroundStyle(.secondary)
                    if s.state == "running" {
                        Text("Audio · " + (s.audioState ?? "unknown") + " · " + String(s.audioFrames ?? 0) + " frames")
                    }
                    ForEach(s.controlHealth ?? [], id: \.system) { h in
                        Divider()
                        Text(h.system + " · " + h.state).bold()
                        Text("Losses \(h.losses) · Recoveries \(h.recoveries) · Channel changes \(h.frequencyChanges)")
                        if let hz=h.lastLockedHz { Text("Last lock · " + mhz(hz) + " MHz") }
                        if let at=h.lastDecodedAt { Text("Last decoded · " + at) }
                        if let seconds=h.lastRecoverySeconds { Text(String(format:"Last recovery · %.1f s",seconds)) }
                    }
                    ForEach(s.receivers ?? [], id: \.streamIndex) { rx in
                        Divider()
                        Text(rx.name + " · " + rx.system).bold()
                        Text(rx.state.replacingOccurrences(of:"_",with:" "))
                        if let hz=rx.frequencyHz { Text(mhz(hz)+" MHz") }
                        if let tg=rx.talkgroupID { Text("Talkgroup \(tg)") }
                        if let slot=rx.tdmaSlot { Text("TDMA slot \(slot+1)") }
                    }
                } else { ProgressView() }
            }.frame(maxWidth:.infinity,alignment:.leading).padding()
        }.frame(width:400,height:310)
        .task {
            while !Task.isCancelled {
                do {
                    let data = try await station.request("p25/status")
                    session = try JSONDecoder().decode(P25Session.self,from:data)
                    unavailable = false
                } catch { unavailable = true }
                try? await Task.sleep(nanoseconds:2_500_000_000)
            }
        }
    }
}

struct MapperView: View {
    @StateObject private var station = Station()
    @State private var create = false
    @State private var showP25 = false
    @State private var chosen: String?
    @State private var confirmStop = false

    var sidebar: some View {
        ScrollView { LazyVStack(alignment:.leading,spacing:6) {
            ForEach([true,false],id:\.self) { active in
                Text(active ? "Scanning" : "Saved lists").font(.headline).foregroundStyle(.secondary).padding(.top,10)
                Group {
                    ForEach(station.jobs.filter { $0.active==active }) { job in
                        Button { station.selected=job.id } label: {
                        HStack {
                            Image(systemName: active ? "waveform" : "list.bullet")
                                .foregroundStyle(active ? Color.green : Color.secondary)
                            VStack(alignment:.leading,spacing:3) {
                                Text(job.name).lineLimit(2)
                                Text(job.mode).font(.caption).foregroundStyle(.secondary)
                            }
                        }.frame(maxWidth:.infinity,alignment:.leading).padding(8)
                        .background(station.selected==job.id ? Color.accentColor.opacity(0.16) : Color.clear,in:RoundedRectangle(cornerRadius:7))
                        .contentShape(Rectangle())
                        }.buttonStyle(.plain)
                    }
                }
            }
        }.padding(.horizontal,12) }.navigationSplitViewColumnWidth(min:220,ideal:260,max:400)
    }
    func summary(_ scan: Scan) -> some View {
        let p=scan.progress
        return VStack(alignment:.leading,spacing:10) {
            HStack {
                Text(scan.name).font(.title2.bold())
                Spacer()
                Button {
                    if scan.active { confirmStop = true }
                    else { Task { await station.toggle(scan) } }
                } label: {
                    Label(scan.active ? "Stop" : "Start",systemImage:scan.active ? "stop.fill":"play.fill")
                }.buttonStyle(.borderedProminent).tint(scan.active ? .red : .accentColor)
                .disabled(!station.online || station.busy || scan.state=="stopping")
                .confirmationDialog("Stop this receiver’s current scan?",isPresented:$confirmStop) {
                    Button("Stop scan",role:.destructive) { Task { await station.toggle(scan) } }
                }
            }
            Text((scan.config.ranges ?? []).map(\.label).joined(separator:", ")+" MHz")
                .lineLimit(2).foregroundStyle(.secondary)
            HStack(spacing:16) {
                Label(p.passesCompleted.formatted()+" passes",systemImage:"repeat")
                Text(p.checksCompleted.formatted()+" checks")
                if let seconds=p.hostRevisitSeconds { Text(String(format:"%.2f s revisit",seconds)) }
                if let rate=p.captureCoverage?.sampleRateHz,rate>0 { Text(mhz(Double(rate))+" MS/s") }
            }.monospacedDigit()
            if scan.active, let label=p.currentLabel { Text(label).foregroundStyle(.secondary) }
            if let warning=p.receiverWarning { Text(warning).foregroundStyle(.orange) }
            if let resets=p.streamResets, resets>0 { Text("Receiver stream resets: \(resets)").foregroundStyle(.secondary) }
            if let error=scan.lastError,!error.isEmpty { Text(error).foregroundStyle(.orange) }
        }.padding(18)
    }
    var body: some View {
        NavigationSplitView { sidebar } detail: {
            VStack(alignment:.leading,spacing:0) {
                if !station.error.isEmpty { Text(station.error).foregroundStyle(.orange).padding() }
                if !station.online {
                    Button("Open station launcher") { NSWorkspace.shared.open(launcher) }.padding()
                }
                if let scan=station.scan {
                    summary(scan)
                    Divider()
                    HStack {
                        Text("Signal log").font(.headline)
                        Text("\(station.results.records.count) of \(station.results.matched)").foregroundStyle(.secondary)
                        Spacer()
                        TextField("Filter signals",text:$station.search).frame(maxWidth:200)
                    }.padding(.horizontal,18).padding(.vertical,12)
                    Table(station.results.records, selection:$chosen) {
                        TableColumn("MHz") { Text(mhz($0.frequencyHz)).monospacedDigit() }.width(min:80,ideal:90)
                        TableColumn("Signal") { item in
                            HStack {
                                if item.identificationVerified { Image(systemName:"checkmark.seal.fill").foregroundStyle(.green) }
                                Text(item.label)
                            }
                        }
                        TableColumn("Hits / checks") { Text("\($0.hits) / \($0.checks)").monospacedDigit() }
                        TableColumn("Peak") { Text(String(format:"%.1f dBFS",$0.strongestDBFS)) }
                    }
                    if let item=station.results.records.first(where:{$0.id==chosen}) {
                        VStack(alignment:.leading,spacing:4) {
                            Text(mhz(item.frequencyHz)+" MHz · "+(item.identificationVerified ? "Verified" : "Unconfirmed")).bold()
                            Text(item.detectionEvidence ?? item.analysisSummary ?? item.signalHint ?? "No decoder evidence yet.")
                            if let last=item.lastSeen { Text("Last heard · "+last).foregroundStyle(.secondary) }
                        }.textSelection(.enabled).padding(14)
                    }
                } else { Text("Choose a scan list or create a new one.").padding() }
                Spacer(minLength:0)
            }
        }.frame(minWidth:900,minHeight:540)
        .toolbar {
            ToolbarItemGroup {
                Label(station.online ? "Connected" : "Connecting",systemImage:"circle.fill")
                    .foregroundStyle(station.online ? Color.green : Color.secondary)
                Button("P25") { showP25.toggle() }
                    .help("P25 session and control channel status")
                    .popover(isPresented:$showP25) { P25Panel(station:station) }
                Button { create=true } label: { Label("New list",systemImage:"plus") }
                    .disabled(!station.online).keyboardShortcut("n")
                Button { NSWorkspace.shared.open(security.appendingPathComponent("bootstrap.html")) }
                    label: { Label("Open browser",systemImage:"safari") }.help("Open the web interface")
            }
        }
        .sheet(isPresented:$create) { NewScan(station:station) }
        .onChange(of:station.selected) { _ in
            station.results=Results(records:[],matched:0)
            chosen=nil
            Task { await station.refresh() }
        }
        .task {
            while !Task.isCancelled {
                await station.refresh()
                if CommandLine.arguments.contains("--check") {
                    try? await Task.sleep(nanoseconds:300_000_000)
                    print("Station check",station.online,station.jobs.count,station.results.matched,station.error)
                    exit(station.online && !station.jobs.isEmpty ? 0 : 1)
                }
                try? await Task.sleep(nanoseconds:2_000_000_000)
            }
        }
    }
}

@main struct MapperStationApp: App {
    var body: some Scene {
        Window("GP-SDR Mapper",id:"mapper") { MapperView() }
            .defaultSize(width:1120,height:720)
    }
}
