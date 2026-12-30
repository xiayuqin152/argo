import LoomKit
import SwiftUI

/// Full question text and all options stay in a scrollable, keyboard-accessible
/// native view. Neither a refresh nor a failed send discards an edited reply.
struct AttentionPanel: View {
    @ObservedObject var center: AttentionCenter

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack {
                Text("等你回答").font(.headline)
                Text("\(center.waiting) 个 Agent").foregroundStyle(.secondary)
                Spacer()
                Button("下一个") { center.focusNext() }.help("\(AttentionHotKey.display) 唤起并跳到下一个等你回答的 Agent")
            }
            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    ForEach(center.upstream) { hint in
                        Text("\(hint.hostName)：\(hint.text)；多个会话同类错误，优先检查共享上游")
                            .font(.subheadline.bold()).foregroundStyle(.orange)
                            .fixedSize(horizontal: false, vertical: true)
                            .padding(10).background(.quaternary, in: RoundedRectangle(cornerRadius: 8))
                    }
                    let entries = center.entries
                    if entries.isEmpty { Text("当前没有等你回答的 Agent").foregroundStyle(.secondary) }
                    ForEach(entries) { entry in
                        AttentionQuestionRow(center: center, entry: entry, initialText: center.failures[entry.id]?.text ?? "",
                                             approveDefault: entry.id == center.entries.first(where: { $0.question.isPermission })?.id)
                    }
                    ForEach(center.detachedFailures) { failure in
                        AttentionQuestionRow(center: center, entry: failure.entry, initialText: failure.text)
                    }
                    // EX1-03: listed only; a stuck run never notifies.
                    let stuck = center.stuck
                    if !stuck.isEmpty {
                        Text("疑似卡住（\(stuck.count)）").font(.subheadline.bold())
                            .help("Argo 怀疑这些 Agent 卡住或原地打转；只列出，不发通知")
                        TimelineView(.periodic(from: .now, by: 30)) { context in
                            VStack(alignment: .leading, spacing: 6) {
                                ForEach(stuck, id: \.id) { s in
                                    HStack {
                                        Text(s.name).font(.subheadline)
                                        Text("\(s.hostName) · \(StuckAgents.elapsed(since: s.since, now: context.date))")
                                            .font(.caption).foregroundStyle(.secondary)
                                        Spacer()
                                        Button("打开 Agent") { center.focus(s.target) }
                                    }
                                }
                            }
                        }
                    }
                    ForEach(center.orderedHosts, id: \.id) { host in
                        HStack(alignment: .top) {
                            Text(host.name)
                            Text(host.online ? "\(host.snapshot?.errors ?? 0) 个出错" : host.status)
                                .foregroundStyle(host.online ? Color.secondary : Color.orange)
                                .textSelection(.enabled)
                        }.font(.caption)
                    }
                    if center.orderedHosts.isEmpty { Text("连接远程后在这里汇总问题").font(.caption).foregroundStyle(.secondary) }
                }.frame(maxWidth: .infinity, alignment: .leading)
            }.frame(maxHeight: 520)
            if let message = center.navigationError { Text(message).font(.caption).foregroundStyle(.red).textSelection(.enabled) }
            if let error = center.hotKeyError { Text(error).font(.caption).foregroundStyle(.orange) }
            Text("\(AttentionHotKey.display) · 跳到下一个等你回答的 Agent").font(.caption).foregroundStyle(.secondary)
        }
        .padding(16)
        .frame(width: 440, height: 600)
    }
}

private struct AttentionQuestionRow: View {
    @ObservedObject var center: AttentionCenter
    let entry: AttentionEntry
    let initialText: String
    /// FT62-02: Return triggers this row's 「去终端批准」 (the first permission row).
    let approveDefault: Bool
    @State private var draftText: String
    private var text: String { draftText }

    init(center: AttentionCenter, entry: AttentionEntry, initialText: String, approveDefault: Bool = false) {
        self.center = center; self.entry = entry
        self.initialText = initialText; self.approveDefault = approveDefault
        _draftText = State(initialValue: center.drafts[entry.id] ?? initialText)
    }

    var body: some View {
        let q = entry.question
        let tag = center.nameTag(entry)
        let title = q.title.isEmpty ? q.name : q.title
        VStack(alignment: .leading, spacing: 8) {
            Text("\(entry.hostName) · \(q.workspace)").font(.caption).foregroundStyle(.secondary)
            HStack {
                Text(title).font(.subheadline.bold())
                if !tag.isEmpty { Text("· \(tag)").font(.caption).foregroundStyle(.secondary) }
                if !q.agent.isEmpty { Text(q.name).font(.caption).foregroundStyle(.secondary) }
                Spacer()
                // FT129-03: redrawn each second while the panel is open, so
                // the minute ticks over without a new snapshot.
                TimelineView(.periodic(from: .now, by: 1)) { context in
                    let hint = center.cacheHint(entry, now: context.date)
                    if !hint.isEmpty {
                        Text(hint).font(.caption).foregroundStyle(.secondary)
                            .help(center.cacheHelp(entry))
                    }
                }
                let open = Button(q.isBrowser ? "打开标签" : q.isBackground ? "接入后台会话"
                                  : q.isPermission ? "去终端批准" : "打开 Agent") { center.focus(entry.target) }
                if approveDefault { open.keyboardShortcut(.defaultAction) } else { open }
            }
            if let asked = WhenText.parse(q.at) {
                // FT44-01: how long it waited, rewritten each minute.
                TimelineView(.periodic(from: .now, by: 60)) { context in
                    Text(WhenText.wait(asked, now: context.date)).font(.caption)
                        .foregroundStyle(WhenText.overnight(asked, now: context.date) ? AnyShapeStyle(.orange) : AnyShapeStyle(.secondary))
                }
            }
            Text(q.question.isEmpty ? "问题内容见终端" : q.question)
                .fixedSize(horizontal: false, vertical: true).textSelection(.enabled)
            if let reason = q.terminalOnly {
                // BG1-21: the host would refuse any reply; 打开 Agent remains.
                Text(reason).font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            } else if let hint = q.followUpHint {
                Text(hint).font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            }
            // B-01 / FT149-02: a browser ask-user is answered on the page, a
            // background job after attaching it; neither takes a reply here.
            if q.acceptsReply { replyControls(q, label: tag.isEmpty ? title : "\(title) · \(tag)") }
        }
        .padding(12)
        .background(.quaternary, in: RoundedRectangle(cornerRadius: 8))
        .onChange(of: center.draftRevision) { _, _ in
            let next = center.drafts[entry.id] ?? initialText
            if draftText != next { draftText = next }
        }
        .onChange(of: initialText) { _, next in
            if center.drafts[entry.id] == nil, draftText != next { draftText = next }
        }
    }

    @ViewBuilder private func replyControls(_ q: AttentionQuestion, label: String) -> some View {
        ForEach(Array(q.options.enumerated()), id: \.offset) { index, option in
            Button { send(option, clear: false) } label: {
                VStack(alignment: .leading, spacing: 2) {
                    Text(option).multilineTextAlignment(.leading)
                    // FT76-02: the note the CLI shows under this option.
                    if let notes = q.optionNotes, index < notes.count, !notes[index].isEmpty {
                        Text(notes[index]).font(.caption).foregroundStyle(.secondary).multilineTextAlignment(.leading)
                    }
                }.frame(maxWidth: .infinity, alignment: .leading)
            }.disabled(center.sending.contains(entry.id))
        }
        TextEditor(text: Binding(
            get: { draftText },
            set: {
                draftText = $0
                center.drafts[entry.id] = $0
            }
        )).font(.body).frame(height: 64)
            .accessibilityLabel("回复 \(label)")
            .overlay(RoundedRectangle(cornerRadius: 4).stroke(.secondary.opacity(0.4)))
        HStack {
            if let note = center.notes[entry.id] {
                Text(note).font(.caption).foregroundStyle(center.failures[entry.id] == nil ? Color.secondary : Color.red)
                    .textSelection(.enabled)
            }
            Spacer()
            Button("发送") { send(text, clear: true) }
                .disabled(center.sending.contains(entry.id) || text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
        }
        if let failure = center.failures[entry.id] {
            Text("待重试回复：\(failure.text)").font(.caption).textSelection(.enabled)
            HStack {
                Button("重试保留的回复") { send(failure.text, clear: false) }
                    .disabled(center.sending.contains(entry.id))
                Button("丢弃保留的回复") { center.discard(entry.id) }
            }
        }
    }

    private func send(_ reply: String, clear: Bool) {
        Task { @MainActor in
            if await center.reply(entry, text: reply), clear, text == reply {
                draftText = ""
                center.drafts[entry.id] = ""
            }
        }
    }
}
