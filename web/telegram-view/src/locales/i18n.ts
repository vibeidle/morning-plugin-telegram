import type { ChatType } from "@/types/telegram";

export interface TelegramCopy {
  noKitTitle: string;
  noKitDesc: string;
  accountUser: string;
  accountBot: string;
  tabChats: string;
  tabDirectory: string;
  tabSearch: string;
  filterSessions: string;
  filterObserved: string;
  filterTopics: string;
  folderAll: string;
  folderUnread: string;
  botFilterAll: string;
  botFilterPrivate: string;
  botFilterGroup: string;
  sectionPinned: string;
  sectionChats: string;
  sectionTopics: string;
  sectionArchived: string;
  backToChats: string;
  topicGeneral: string;
  topicOpen: string;
  topicClosed: string;
  topicClosedNotice: string;
  topicNoReplies: string;
  topicsCount: (count: number) => string;
  groupDetailsAction: string;
  pinnedLabel: string;
  botObservedFooter: (count: number) => string;
  membersCount: (count: number) => string;
  subscribersCount: (count: number) => string;
  repliesCount: (count: number) => string;
  readonlyChannel: string;
  readonlyChannelFooter: string;
  backupBadge: string;
  backupBanner: string;
  connectingBanner: string;
  reconnectingBanner: string;
  floodWaitBanner: (countdown: string) => string;
  authExpiredBanner: string;
  frozenBanner: string;
  webhookConflictBanner: string;
  proxyErrorBanner: string;
  openAdminAction: string;
  privacyModeBanner: string;
  privacyModeGuide: string;
  dismissNotice: string;
  actionSearch: string;
  actionDetails: string;
  actionRefresh: string;
  historySyncedTo: (timeText: string) => string;
  historyNoEarlierLocal: string;
  historyComplete: string;
  historyBackfill: string;
  historyBackfilling: string;
  directorySyncingNotice: string;
  autoLoadingHistory: string;
  historyLoadMoreLocal: string;
  historyLoadingMore: string;
  historyPausedFlood: (sec: number) => string;
  botHistoryNote: string;
  loadMoreSessions: string;
  loadingMoreSessions: string;
  sessionLoadError: string;
  uploadFailed: string;
  uploadRetry: string;
  uploadErrorBlocksSend: string;
  searchErrorPrefix: string;
  selectConversation: string;
  selectConversationHint: string;
  noMessages: string;
  noSessions: string;
  youBadge: string;
  editedLabel: string;
  forwardedFrom: (name: string) => string;
  replyAction: string;
  editAction: string;
  deleteAction: string;
  reactAction: string;
  reactionMore: string;
  reactionPickerAllTitle: string;
  emojiCatFrequent: string;
  emojiCatSmileys: string;
  emojiCatGestures: string;
  emojiCatSymbols: string;
  copyCode: string;
  copiedToast: string;
  spoilerReveal: string;
  spoilerHide: string;
  mediaSpoilerLabel: string;
  transcriptLabel: string;
  botKeyboardNote: string;
  viewsCount: (count: string) => string;
  forwardsCount: (count: string) => string;
  postAuthorLabel: (author: string) => string;
  commentsButton: (count: number) => string;
  commentsDrawerTitle: string;
  commentsLinkedTo: (groupLabel: string) => string;
  commentsLoading: string;
  commentsLoadMore: string;
  commentsLoadingMore: string;
  commentsUnavailable: string;
  commentsEmpty: string;
  commentPlaceholder: string;
  commentSend: string;
  pollAnonymous: string;
  pollPublic: string;
  pollSingle: string;
  pollQuiz: string;
  pollMulti: string;
  pollClosed: string;
  pollOptionVotes: (count: number) => string;
  pollVoters: (count: number) => string;
  pollYouVoted: string;
  pollSubmitVote: string;
  pollSubmitting: string;
  pollRetractVote: string;
  composerPlaceholder: (target: string) => string;
  composerEditBanner: string;
  composerReplyBanner: (sender: string) => string;
  composerAttach: string;
  composerEmoji: string;
  composerCommandsMenu: string;
  composerBotCommandsSubnote: string;
  composerFormatMenu: string;
  composerHtmlModeLabel: string;
  composerHtmlModeOff: string;
  formatBold: string;
  formatItalic: string;
  formatStrike: string;
  formatInlineCode: string;
  formatCodeBlock: string;
  formatSpoiler: string;
  formatQuote: string;
  composerSend: string;
  composerSaveEdit: string;
  composerCancel: string;
  composerHint: string;
  slashCommandsLabel: string;
  mentionAutocompleteLabel: string;
  detailsTitle: string;
  detailFieldName: string;
  detailFieldUsername: string;
  detailFieldType: string;
  detailFieldMembers: string;
  detailFieldDC: string;
  detailFieldSyncedTo: string;
  chatTypeLabels: Record<ChatType, string>;
  botScopeHeading: string;
  botCanReceiveAll: string;
  botPrivacyOnlyCommands: string;
  botCapDirectMessages: string;
  botCapGroupCommands: (handle: string) => string;
  botCapReplies: string;
  botCapAllGroupMessages: (canReadAll: boolean) => string;
  botCapHistoryBackfill: string;
  botCapDirectoryFolders: string;
  botLimitsHeading: string;
  botLimitDownload: string;
  botLimitPhoto: string;
  botLimitUpload: string;
  botCommandsHeading: string;
  botCommandsHint: string;
  sessionInfoHeading: string;
  manageTelegram: string;
  directoryContacts: string;
  directoryGroups: string;
  peerResolvePlaceholder: string;
  peerResolveSubmit: string;
  searchPlaceholder: string;
  searchInSessionPlaceholder: string;
  searchEmpty: string;
  closeLabel: string;
  deleteConfirm: string;
  loading: string;
  errSendMessage: string;
  errEditMessage: string;
  errDeleteMessage: string;
  errReact: string;
  errBackfillPersonalOnly: string;
  errBackfillHistory: string;
  errCallback: string;
  errVotePoll: string;
  errSendComment: string;
  errLoadComments: string;
  errPeerResolve: string;
  userProfileTitle: string;
  userProfilePhone: string;
  userProfileBio: string;
  userProfileSendMessage: string;
  userProfileOpeningChat: string;
  userProfileAdditionalHandles: string;
  deletedAccountLabel: string;
  contactBadge: string;
  replyOriginalDeleted: string;
  quoteOriginalDeletedNote: string;
  replyJumpLabel: string;
  replyMediaPhoto: string;
  replyMediaVideo: string;
  replyMediaVideoNote: string;
  replyMediaVoice: string;
  replyMediaFile: string;
  replyMediaPoll: string;
  replyMediaGif: string;
  replyMediaSticker: string;
  quoteSelectionAction: string;
  copySelectionAction: string;
  composerQuoteBanner: (sender: string) => string;
  jumpWindowBanner: string;
  jumpWindowLoadOlder: string;
  jumpWindowLoadNewer: string;
  jumpWindowLoadingMore: string;
  jumpWindowOfflineBoundary: string;
  jumpWindowTargetDeleted: string;
  jumpWindowTargetNotFound: string;
  jumpWindowLoadError: string;
  returnToPreviousPosition: string;
  jumpToLatest: string;
  emptyDirectChatHint: string;
  membershipPreviewFooter: string;
  membershipLeftPublicFooter: string;
  membershipLeftPrivateFooter: string;
  membershipLeftBotFooter: string;
  errPeerHashUnavailable: string;
  errOpenSession: string;
  errOpenSessionReadOnly: string;
  // PR #2a Inspector, Namecard, Pinned Bar & Presence copy
  userProfileViewFull: string;
  inspectorBack: string;
  inspectorTitleUser: string;
  inspectorTitleBot: string;
  inspectorTitleGroup: string;
  inspectorTitleChannel: string;
  inspectorRefresh: string;
  inspectorOpenChat: string;
  inspectorOpenGroup: string;
  inspectorOpenChannel: string;
  inspectorOnlineCount: (count: number) => string;
  inspectorStatusMuted: string;
  inspectorStatusBlocked: string;
  inspectorStatusLeft: string;
  inspectorStatusPreview: string;
  inspectorFieldAnnouncement: string;
  inspectorFieldInviteLink: string;
  inspectorFieldLinkedDiscussion: string;
  inspectorFieldLinkedChannel: string;
  inspectorFieldBoosts: string;
  inspectorBoostLevel: (level: number) => string;
  inspectorBotPrivacyHeading: string;
  inspectorBotPrivacyCommandsOnly: string;
  inspectorBotPrivacyAllMessages: string;
  inspectorBotPrivacyUnknown: string;
  inspectorBotCanJoinGroups: string;
  inspectorBotCannotJoinGroups: string;
  inspectorTabMembers: string;
  inspectorTabCommonGroups: string;
  inspectorMembersSearchPlaceholder: string;
  inspectorMembersFilterAll: string;
  inspectorMembersFilterAdmins: string;
  inspectorMembersFilterBots: string;
  inspectorMembersRoleOwner: string;
  inspectorMembersRoleAdmin: string;
  inspectorMembersHidden: string;
  inspectorMembersEmpty: string;
  inspectorMembersScopeNotice: string;
  inspectorMembersBotAdminsNote: (total: number) => string;
  inspectorCommonGroupsEmpty: string;
  inspectorLoadMore: string;
  inspectorLoadingMore: string;
  inspectorCopyIdLabel: string;
  pinnedBarSingle: string;
  pinnedBarCounter: (current: number, total: number) => string;
  pinnedBarCounterCapped: (current: number, reachable: number, total: number) => string;
  pinnedBarPrev: string;
  pinnedBarNext: string;
  pinnedBarJumpLabel: string;
  directoryOnlineCount: (count: number) => string;
  // PR #2b Write Actions, Five-Entity Menus, Operation Dialogs & Interactive Bottom Bars
  actionMore: string;
  actionMute: string;
  actionUnmute: string;
  mute1Hour: string;
  mute8Hours: string;
  mute24Hours: string;
  muteForever: string;
  muteToastSuccess: (label: string) => string;
  unmuteToastSuccess: string;
  actionAddContact: string;
  actionDeleteContact: string;
  confirmDeleteContactTitle: (name: string) => string;
  confirmDeleteContactBody: string;
  contactAddedToast: (name: string) => string;
  contactDeletedToast: string;
  actionShareContact: string;
  actionAddToGroup: string;
  actionInviteMembers: string;
  actionCopyLink: string;
  actionCopyPublicLink: string;
  actionCopyInviteLink: string;
  actionBlockUser: string;
  actionUnblockUser: string;
  confirmBlockUserTitle: (name: string) => string;
  confirmBlockUserBody: string;
  userBlockedToast: string;
  userUnblockedToast: string;
  actionStopBlockBot: string;
  actionUnblockRestartBot: string;
  confirmStopBotTitle: (name: string) => string;
  confirmStopBotBody: string;
  botStoppedToast: string;
  botRestartedToast: string;
  actionReportUser: string;
  actionReportBot: string;
  actionReportGroup: string;
  actionReportChannel: string;
  actionLeaveGroup: string;
  actionLeaveChannel: string;
  confirmLeaveGroupTitle: (name: string) => string;
  confirmLeaveChannelTitle: (name: string) => string;
  confirmLeavePublicBody: string;
  confirmLeavePrivateBody: string;
  confirmLeaveBotBody: string;
  confirmLeaveChannelBody: string;
  leftGroupToast: string;
  leftChannelToast: string;
  actionPinMessage: string;
  actionUnpinMessage: string;
  actionForwardMessage: string;
  actionReportMessage: string;
  pinnedBarUnpin: string;
  messagePinnedToast: string;
  messageUnpinnedToast: string;
  dialogCancel: string;
  dialogClose: string;
  dialogBack: string;
  dialogRetry: string;
  dialogSearchPlaceholder: string;
  inviteMembersTitle: (name: string) => string;
  addPeerToGroupsTitle: (name: string) => string;
  inviteSubmit: string;
  inviteSubmitting: string;
  inviteNoCandidates: string;
  inviteSuccessToast: (count: number) => string;
  inviteResultSummary: (invited: number, skipped: number) => string;
  inviteSkippedHeading: string;
  inviteSkipReasons: Record<string, string>;
  forwardDialogTitle: string;
  forwardTopicLabel: string;
  forwardTopicGeneral: string;
  forwardSubmit: string;
  forwardSubmitting: string;
  forwardSuccessInline: (target: string) => string;
  forwardNoTargets: string;
  shareContactDialogTitle: (name: string) => string;
  shareContactSubmit: string;
  shareContactSubmitting: string;
  shareContactSuccessInline: (target: string) => string;
  peerReportTitle: (name: string) => string;
  peerReportDescription: string;
  peerReportNoteLabel: string;
  peerReportNotePlaceholder: string;
  peerReportSubmit: string;
  peerReportSubmitting: string;
  peerReportSuccessToast: string;
  peerReportReasons: Record<
    "spam" | "violence" | "pornography" | "child_abuse" | "copyright" | "fake" | "other",
    string
  >;
  messageReportTitle: string;
  messageReportChooseFallback: string;
  messageReportCommentLabel: string;
  messageReportCommentPlaceholder: string;
  messageReportCommentRequired: string;
  messageReportCommentOptional: string;
  messageReportSubmit: string;
  messageReportSubmitting: string;
  messageReportSuccess: string;
  membershipJoinBtn: string;
  membershipJoiningBtn: string;
  membershipRejoinBtn: string;
  membershipJoinedToast: string;
  membershipRequestSentStatus: string;
  membershipVerificationRequiredStatus: (botRef: string) => string;
  membershipVerificationBotFallback: string;
  dialogOfflineNotice: string;
  errActionFailed: string;
  // PR #3 Shared Media 8-Tab, L3 Expanded Table, Left-Column In-Chat Search, Public Discovery & Voice Transcription
  inspectorExpandBrowse: string;
  inspectorCollapseBrowse: string;
  inspectorTabMedia: string;
  inspectorTabFiles: string;
  inspectorTabLinks: string;
  inspectorTabVoice: string;
  inspectorTabPolls: string;
  inspectorTabGifs: string;
  inspectorTabMusic: string;
  sharedCountInexactHint: string;
  sharedScopeBotNotice: string;
  sharedScopeOfflineNotice: string;
  sharedMediaSubAll: string;
  sharedMediaSubPhotos: string;
  sharedMediaSubVideos: string;
  sharedLocateInChat: string;
  sharedFilterFilesPlaceholder: string;
  sharedFilterLinksPlaceholder: string;
  sharedEmpty: string;
  sharedTableColFileName: string;
  sharedTableColSize: string;
  sharedTableColSender: string;
  sharedTableColDate: string;
  sharedTableColLinkTitle: string;
  sharedTableColDurationTranscript: string;
  sharedTableColTrackArtist: string;
  sharedTableColDuration: string;
  sharedTableColActions: string;
  sharedPollOpen: string;
  sharedOpenLink: string;
  sharedDownloadFile: string;
  inChatSearchExitScope: string;
  inChatSearchKeywordPlaceholder: string;
  inChatSearchFilterSender: string;
  inChatSearchFilterAllSenders: string;
  inChatSearchFilterType: string;
  inChatSearchFilterAllTypes: string;
  inChatSearchFilterPinned: string;
  inChatSearchFilterMentions: string;
  inChatSearchEmptyPrompt: string;
  inChatSearchSuggestSenders: string;
  inChatSearchNoHits: string;
  inChatSearchEmptyPageHasMore: string;
  inChatSearchContinueOlder: string;
  inChatSearchBackupNotice: string;
  inChatSearchClearFilters: string;
  inChatSearchLoadMore: string;
  inChatSearchKinds: Record<
    "all" | "media" | "photos" | "videos" | "files" | "links" | "voice" | "music" | "gifs" | "polls",
    string
  >;
  globalSearchLocalSessionsHeading: string;
  globalSearchLocalMessagesHeading: string;
  globalSearchPublicHeading: string;
  globalSearchPublicJoinedBadge: string;
  globalSearchPublicOpening: string;
  globalSearchPublicEmpty: string;
  transcribeAction: string;
  transcribePending: string;
  transcribeTrialRemaining: (remaining: number) => string;
  transcribeErrPremiumRequired: string;
  transcribeErrQuotaExceeded: string;
  transcribeErrGeneric: string;
  // Wave 1 prototype alignment copy
  newDirectChatAction: string;
  newDirectChatPlaceholder: string;
  newDirectChatLookup: (query: string) => string;
  newDirectChatNoContacts: string;
  directorySearchPlaceholder: string;
  directorySectionOnline: string;
  directorySectionOther: string;
  directorySectionBots: string;
  directoryEmpty: string;
  botViewScopeAction: string;
  botAccountScopeTitle: string;
  botCanDoHeading: string;
  botCannotDoHeading: string;
  inChatSearchHitCounter: (currentIndex: number, total: number) => string;
  inChatSearchPrevHit: string;
  inChatSearchNextHit: string;
  inChatSearchMembersLoading: string;
  globalSearchContactsHeading: string;
  inspectorTabMore: string;
  inspectorBotCommandsShowAll: (count: number) => string;
  inspectorBotCommandsCollapse: string;
  commentsViewInGroup: string;
  userProfileCommonGroups: (count: number) => string;
  userProfileViewProfile: string;
  clearSearchLabel: string;
  // Wave 2 prototype alignment copy
  transcribeHideAction: string;
  mediaImageUnavailable: string;
  mediaImageRetry: string;
  voiceErrUnsupported: string;
  voiceErrNetwork: string;
  voiceErrDecode: string;
  voiceErrGeneric: string;
  voiceLoadingLabel: string;
  videoNotePlayLabel: string;
  videoNotePauseLabel: string;
  videoNoteMuteLabel: string;
  videoNoteUnmuteLabel: string;
  videoNoteErrGeneric: string;
  videoPlayFallbackLabel: string;
  actionCopyText: string;
  actionCopyMessageLink: string;
  actionDeleteMessage: string;
  confirmDeleteMessageTitle: string;
  confirmDeleteMessageBody: string;
  receiptSent: string;
  receiptRead: string;
  pinnedBarViewAll: string;
  openDiscussionGroup: string;
  composerBotPlaceholder: (username: string) => string;
  blockedUserFooter: (name: string) => string;
  stoppedBotFooter: (name: string) => string;
  restartBotBtn: string;
  deletedAccountFooter: string;
  animatedStickerLabel: string;
  unreadNewMessagesDivider: string;
  jumpWindowLoading: string;
  jumpWindowRetry: string;
  jumpWindowLoadFailedRetry: string;
  directoryFilterAll: string;
  directoryFilterContacts: string;
  directoryFilterGroups: string;
  directoryFilterBots: string;
  directorySectionContacts: string;
  directorySectionGroups: string;
  directoryLoadMore: string;
  directoryLoadingMore: string;
}

export const zhCopy: TelegramCopy = {
  noKitTitle: "此通道视图需要更新版本的 Morning",
  noKitDesc: "当前宿主未注入 window.morningKit 视图运行时，请升级 Morning 客户端后重新打开此 Telegram 通道视图。",
  accountUser: "个人号",
  accountBot: "Bot",
  tabChats: "会话",
  tabDirectory: "通讯录",
  tabSearch: "搜索",
  filterSessions: "搜索会话、@username 或消息",
  filterObserved: "搜索会话或消息",
  filterTopics: "筛选话题",
  folderAll: "全部",
  folderUnread: "未读",
  botFilterAll: "全部",
  botFilterPrivate: "私聊",
  botFilterGroup: "群组",
  sectionPinned: "置顶",
  sectionChats: "会话",
  sectionTopics: "话题",
  sectionArchived: "已归档会话",
  backToChats: "全部会话",
  topicGeneral: "General",
  topicOpen: "话题开放中",
  topicClosed: "话题已关闭",
  topicClosedNotice: "此话题已关闭，暂不支持发送新消息。",
  topicNoReplies: "暂无回复",
  topicsCount: (count) => `${count.toLocaleString("zh-CN")} 个话题`,
  groupDetailsAction: "群组详情",
  pinnedLabel: "已置顶",
  botObservedFooter: (count) => `共 ${count} 个已观测会话。Bot 只能看到接入之后的消息。`,
  membersCount: (count) => `${count.toLocaleString("zh-CN")} 位成员`,
  subscribersCount: (count) => `${count.toLocaleString("zh-CN")} 位订阅者`,
  repliesCount: (count) => `${count.toLocaleString("zh-CN")} 条回复`,
  readonlyChannel: "只读频道",
  readonlyChannelFooter: "只读广播频道 · 仅管理员可发布",
  backupBadge: "离线备份",
  backupBanner: "当前为本地备份（只读），守护进程离线，已禁用发送与修改操作。",
  connectingBanner: "正在连接 Telegram…",
  reconnectingBanner: "连接断开，正在重连…",
  floodWaitBanner: (countdown) => `Telegram 触发限流，预计 ${countdown} 后恢复，本地历史仍可阅读。`,
  authExpiredBanner: "登录态已失效，本地历史仍可只读浏览。",
  frozenBanner: "当前账号处于受限状态（FROZEN），写操作已暂停。",
  webhookConflictBanner: "检测到外部 Webhook 冲突，Bot 长轮询已暂停。",
  proxyErrorBanner: "全局代理连通异常，Telegram 连接已中断。",
  openAdminAction: "前往管理页 →",
  privacyModeBanner: "隐私模式已开启：群内仅接收 /命令、@提及与回复消息。",
  privacyModeGuide: "查看配置指引",
  dismissNotice: "关闭提示",
  actionSearch: "搜索",
  actionDetails: "详情",
  actionRefresh: "刷新",
  historySyncedTo: (timeText) => `本地已同步至 ${timeText}，更早的消息尚未下载`,
  historyNoEarlierLocal: "尚无更早本地记录",
  historyComplete: "已同步该会话全部历史消息",
  historyBackfill: "回溯更早历史",
  historyBackfilling: "正在回溯历史…",
  directorySyncingNotice: "正在同步会话与群组详情…",
  autoLoadingHistory: "正在加载最近历史消息…",
  historyLoadMoreLocal: "加载更早消息",
  historyLoadingMore: "正在加载更早消息…",
  historyPausedFlood: (sec) => `回溯因限流暂停（${sec}s 后重试）`,
  botHistoryNote: "Bot 仅保留接入后观测到的消息，无法拉取更早历史。",
  loadMoreSessions: "加载更多会话",
  loadingMoreSessions: "正在加载更多会话…",
  sessionLoadError: "无法加载该会话信息，请重试。",
  uploadFailed: "上传失败",
  uploadRetry: "重试",
  uploadErrorBlocksSend: "存在上传失败的附件，请移除或重试后再发送。",
  searchErrorPrefix: "搜索失败",
  selectConversation: "选择一个会话开始浏览",
  selectConversationHint: "支持个人号多文件夹、Forum 话题树、广播频道讨论区与 Bot 自适应视图。",
  noMessages: "暂无消息",
  noSessions: "暂无匹配会话",
  youBadge: "你",
  editedLabel: "已编辑",
  forwardedFrom: (name) => `转发自 ${name}`,
  replyAction: "回复",
  editAction: "编辑",
  deleteAction: "删除",
  reactAction: "添加表情回应",
  reactionMore: "更多表情回应",
  reactionPickerAllTitle: "Telegram 标准表情（73）",
  emojiCatFrequent: "常用",
  emojiCatSmileys: "表情",
  emojiCatGestures: "手势",
  emojiCatSymbols: "符号",
  copyCode: "复制代码",
  copiedToast: "已复制到剪贴板",
  spoilerReveal: "剧透 · 点击显示",
  spoilerHide: "隐藏剧透",
  mediaSpoilerLabel: "含剧透媒体 · 点击查看",
  transcriptLabel: "语音转写",
  botKeyboardNote: "回调按钮由群成员在 Telegram 内点击，守护进程自动应答。",
  viewsCount: (count) => `${count} 浏览`,
  forwardsCount: (count) => `${count} 转发`,
  postAuthorLabel: (author) => `署名 ${author}`,
  commentsButton: (count) => `${count} 条评论`,
  commentsDrawerTitle: "讨论区评论",
  commentsLinkedTo: (groupLabel) => `关联至 ${groupLabel}`,
  commentsLoading: "正在加载讨论区评论…",
  commentsLoadMore: "加载更多评论",
  commentsLoadingMore: "正在加载更多评论…",
  commentsUnavailable: "当前账号不支持 post.comments 评论拉取能力。",
  commentsEmpty: "暂无评论，来发表第一条讨论吧。",
  commentPlaceholder: "发表讨论区评论…",
  commentSend: "发送评论",
  pollAnonymous: "匿名投票",
  pollPublic: "公开投票",
  pollSingle: "单选",
  pollQuiz: "测验",
  pollMulti: "多选",
  pollClosed: "已结束",
  pollOptionVotes: (count) => `${count.toLocaleString("zh-CN")} 票`,
  pollVoters: (count) => `共 ${count.toLocaleString("zh-CN")} 票`,
  pollYouVoted: "你已投票",
  pollSubmitVote: "提交投票",
  pollSubmitting: "投票中…",
  pollRetractVote: "撤销投票",
  composerPlaceholder: (target) => `发消息给 ${target}`,
  composerEditBanner: "正在编辑消息",
  composerReplyBanner: (sender) => `回复 ${sender}`,
  composerAttach: "添加附件",
  composerEmoji: "插入表情",
  composerCommandsMenu: "Bot 命令菜单",
  composerBotCommandsSubnote: "当前 Bot 已配置命令 · 点击插入",
  composerFormatMenu: "文本格式",
  composerHtmlModeLabel: "HTML 格式已开启",
  composerHtmlModeOff: "切换回纯文本发送",
  formatBold: "粗体",
  formatItalic: "斜体",
  formatStrike: "删除线",
  formatInlineCode: "行内代码",
  formatCodeBlock: "代码块",
  formatSpoiler: "剧透隐藏",
  formatQuote: "引用块",
  composerSend: "发送",
  composerSaveEdit: "保存修改",
  composerCancel: "取消",
  composerHint: "Enter 发送 · Shift + Enter 换行",
  slashCommandsLabel: "Bot 命令补全",
  mentionAutocompleteLabel: "提及群成员",
  detailsTitle: "会话与账号详情",
  detailFieldName: "名称",
  detailFieldUsername: "用户名",
  detailFieldType: "类型",
  detailFieldMembers: "成员",
  detailFieldDC: "数据中心",
  detailFieldSyncedTo: "同步至",
  chatTypeLabels: {
    private: "私聊",
    bot: "Bot",
    group: "群组",
    supergroup: "超级群",
    channel: "频道",
  },
  botScopeHeading: "Bot 能力与接收边界",
  botCanReceiveAll: "隐私模式已关闭：可接收群内所有普通消息、/命令、@提及与回复。",
  botPrivacyOnlyCommands: "隐私模式已开启：群内仅接收 /命令、@提及与回复消息；无法读取加入前历史及消息删除通知。",
  botCapDirectMessages: "私聊全部消息",
  botCapGroupCommands: (handle) => `群组 ${handle} 与 /命令`,
  botCapReplies: "对 Bot 的回复",
  botCapAllGroupMessages: (canReadAll) =>
    canReadAll
      ? "关闭 Privacy Mode 后的全群消息（已开启）"
      : "关闭 Privacy Mode 后的全群消息（当前受隐私模式限制）",
  botCapHistoryBackfill: "历史消息回溯",
  botCapDirectoryFolders: "通讯录与文件夹",
  botLimitsHeading: "文件大小上限（Bot API HTTPS）",
  botLimitDownload: "接收文件",
  botLimitPhoto: "发送图片",
  botLimitUpload: "发送其他文件",
  botCommandsHeading: "已配置命令",
  botCommandsHint: "由群成员向 Bot 发送触发，在 @BotFather 中修改。",
  sessionInfoHeading: "当前会话信息",
  manageTelegram: "管理 Telegram",
  directoryContacts: "联系人",
  directoryGroups: "群组与频道",
  peerResolvePlaceholder: "输入 @username、t.me/… 或手机号直达",
  peerResolveSubmit: "解析",
  searchPlaceholder: "搜索全部消息内容…",
  searchInSessionPlaceholder: "在当前会话内搜索…",
  searchEmpty: "未找到匹配消息",
  closeLabel: "关闭",
  deleteConfirm: "确认删除该消息？",
  loading: "加载中…",
  errSendMessage: "发送消息失败",
  errEditMessage: "编辑消息失败",
  errDeleteMessage: "删除消息失败",
  errReact: "表情回应失败",
  errBackfillPersonalOnly: "仅个人号支持历史回溯。",
  errBackfillHistory: "回溯历史消息失败",
  errCallback: "回调操作失败",
  errVotePoll: "提交投票失败",
  errSendComment: "发送评论失败",
  errLoadComments: "加载评论失败",
  errPeerResolve: "解析会话失败",
  userProfileTitle: "用户信息",
  userProfilePhone: "手机号",
  userProfileBio: "简介",
  userProfileSendMessage: "发消息",
  userProfileOpeningChat: "正在打开会话…",
  userProfileAdditionalHandles: "其他用户名",
  deletedAccountLabel: "已注销",
  contactBadge: "联系人",
  replyOriginalDeleted: "原消息已删除",
  quoteOriginalDeletedNote: "原消息已删除，仅保留当时的摘录",
  replyJumpLabel: "查看原消息",
  replyMediaPhoto: "[图片]",
  replyMediaVideo: "[视频]",
  replyMediaVideoNote: "[圆视频]",
  replyMediaVoice: "[语音]",
  replyMediaFile: "[文件]",
  replyMediaPoll: "[投票]",
  replyMediaGif: "[GIF]",
  replyMediaSticker: "[贴纸]",
  quoteSelectionAction: "引用所选",
  copySelectionAction: "复制",
  composerQuoteBanner: (sender) => `引用 ${sender}`,
  jumpWindowBanner: "正在查看历史定位上下文",
  jumpWindowLoadOlder: "加载更早上下文",
  jumpWindowLoadNewer: "加载更新上下文",
  jumpWindowLoadingMore: "正在加载上下文…",
  jumpWindowOfflineBoundary: "已到达本地离线缓存边界，更多上下文需联网后查看。",
  jumpWindowTargetDeleted: "目标原消息已被删除。",
  jumpWindowTargetNotFound: "未找到目标消息，可能已被删除或暂未同步。",
  jumpWindowLoadError: "无法加载目标消息上下文，请稍后重试。",
  returnToPreviousPosition: "回到刚才的位置",
  jumpToLatest: "跳回最新消息",
  emptyDirectChatHint: "还没有消息。发送第一条消息后，会话会出现在列表里。",
  membershipPreviewFooter: "正在预览此公开会话，加入后会出现在会话列表里",
  membershipLeftPublicFooter: "你已退出该会话，历史消息已保留",
  membershipLeftPrivateFooter: "你已退出该群组，重新加入需要新的邀请链接",
  membershipLeftBotFooter: "Bot 已退出该群组，需由群管理员重新邀请入群",
  errPeerHashUnavailable: "无法解析该用户的会话凭据，请从其近期消息重试或在 Telegram 官方客户端发起私聊。",
  errOpenSession: "无法发起私聊，请稍后重试。",
  errOpenSessionReadOnly: "当前为只读或离线状态，无法创建新的私聊会话。",
  userProfileViewFull: "查看完整资料",
  inspectorBack: "返回",
  inspectorTitleUser: "个人资料",
  inspectorTitleBot: "机器人资料",
  inspectorTitleGroup: "群组资料",
  inspectorTitleChannel: "频道资料",
  inspectorRefresh: "刷新资料",
  inspectorOpenChat: "打开会话",
  inspectorOpenGroup: "打开群组",
  inspectorOpenChannel: "打开频道",
  inspectorOnlineCount: (count) => `${count.toLocaleString("zh-CN")} 人在线`,
  inspectorStatusMuted: "已静音",
  inspectorStatusBlocked: "已屏蔽",
  inspectorStatusLeft: "已退出",
  inspectorStatusPreview: "预览中",
  inspectorFieldAnnouncement: "简介",
  inspectorFieldInviteLink: "邀请链接",
  inspectorFieldLinkedDiscussion: "讨论组",
  inspectorFieldLinkedChannel: "关联频道",
  inspectorFieldBoosts: "助推",
  inspectorBoostLevel: (level) => `等级 ${level}`,
  inspectorBotPrivacyHeading: "群聊隐私模式",
  inspectorBotPrivacyCommandsOnly: "仅响应命令",
  inspectorBotPrivacyAllMessages: "可读全部群消息",
  inspectorBotPrivacyUnknown: "未知",
  inspectorBotCanJoinGroups: "允许被拉入群组",
  inspectorBotCannotJoinGroups: "不支持加入群组",
  inspectorTabMembers: "成员",
  inspectorTabCommonGroups: "共同群组",
  inspectorMembersSearchPlaceholder: "搜索成员",
  inspectorMembersFilterAll: "全部",
  inspectorMembersFilterAdmins: "管理员",
  inspectorMembersFilterBots: "机器人",
  inspectorMembersRoleOwner: "群主",
  inspectorMembersRoleAdmin: "管理员",
  inspectorMembersHidden: "成员列表已隐藏",
  inspectorMembersEmpty: "没有匹配的成员",
  inspectorMembersScopeNotice: "Bot 权限限制：仅可查看群管理员列表",
  inspectorMembersBotAdminsNote: (total) =>
    total > 0
      ? `群里共 ${total.toLocaleString("zh-CN")} 人。Telegram 只允许 Bot 列出管理员。`
      : "Telegram 只允许 Bot 列出管理员。",
  inspectorCommonGroupsEmpty: "暂无共同群组",
  inspectorLoadMore: "加载更多",
  inspectorLoadingMore: "加载中…",
  inspectorCopyIdLabel: "复制数字 ID",
  pinnedBarSingle: "置顶消息",
  pinnedBarCounter: (current, total) => `置顶 ${current}/${total}`,
  pinnedBarCounterCapped: (current, reachable, total) => `置顶 ${current}/${reachable} (共 ${total})`,
  pinnedBarPrev: "上一条置顶",
  pinnedBarNext: "下一条置顶",
  pinnedBarJumpLabel: "跳转到置顶消息",
  directoryOnlineCount: (count) => `${count} 人在线`,
  actionMore: "更多操作",
  actionMute: "静音",
  actionUnmute: "取消静音",
  mute1Hour: "1 小时",
  mute8Hours: "8 小时",
  mute24Hours: "24 小时",
  muteForever: "永久静音",
  muteToastSuccess: (label) => `已静音（${label}）`,
  unmuteToastSuccess: "已取消静音",
  actionAddContact: "添加为联系人",
  actionDeleteContact: "删除联系人",
  confirmDeleteContactTitle: (name) => `删除联系人 ${name}？`,
  confirmDeleteContactBody: "本地聊天记录会保留，对方不会收到通知。",
  contactAddedToast: (name) => `已将 ${name} 添加为联系人`,
  contactDeletedToast: "已删除联系人",
  actionShareContact: "分享联系人名片",
  actionAddToGroup: "添加到群组",
  actionInviteMembers: "邀请成员",
  actionCopyLink: "复制链接",
  actionCopyPublicLink: "复制公开链接",
  actionCopyInviteLink: "复制邀请链接",
  actionBlockUser: "屏蔽此用户",
  actionUnblockUser: "取消屏蔽",
  confirmBlockUserTitle: (name) => `屏蔽 ${name}？`,
  confirmBlockUserBody: "对方将无法给你发送消息，也看不到你的在线状态。共同群组不受影响。",
  userBlockedToast: "已屏蔽此用户",
  userUnblockedToast: "已取消屏蔽",
  actionStopBlockBot: "停用并屏蔽机器人",
  actionUnblockRestartBot: "取消屏蔽并重启机器人",
  confirmStopBotTitle: (name) => `停用并屏蔽 ${name}？`,
  confirmStopBotBody: "停用后它将无法再向你发送消息，之后可以随时取消屏蔽并重启。",
  botStoppedToast: "已停用并屏蔽机器人",
  botRestartedToast: "已取消屏蔽并重启机器人",
  actionReportUser: "举报用户",
  actionReportBot: "举报机器人",
  actionReportGroup: "举报群组",
  actionReportChannel: "举报频道",
  actionLeaveGroup: "离开群组",
  actionLeaveChannel: "离开频道",
  confirmLeaveGroupTitle: (name) => `离开 ${name}？`,
  confirmLeaveChannelTitle: (name) => `离开 ${name}？`,
  confirmLeavePublicBody: "离开后本地历史消息仍会保留，之后可通过公开链接重新加入。",
  confirmLeavePrivateBody: "离开后本地历史消息仍会保留，但重新加入需要新的邀请链接。",
  confirmLeaveBotBody: "离开后本地历史消息仍会保留，Bot 无法自行重新加入，需由群管理员重新邀请入群。",
  confirmLeaveChannelBody: "离开后本地历史消息仍会保留，你将不再收到新帖子。",
  leftGroupToast: "已离开群组",
  leftChannelToast: "已离开频道",
  actionPinMessage: "置顶",
  actionUnpinMessage: "取消置顶",
  actionForwardMessage: "转发",
  actionReportMessage: "举报消息",
  pinnedBarUnpin: "取消置顶",
  messagePinnedToast: "已置顶消息",
  messageUnpinnedToast: "已取消置顶",
  dialogCancel: "取消",
  dialogClose: "关闭",
  dialogBack: "上一步",
  dialogRetry: "重试",
  dialogSearchPlaceholder: "搜索名称或 @username",
  inviteMembersTitle: (name) => `邀请成员到 ${name}`,
  addPeerToGroupsTitle: (name) => `将 ${name} 添加到群组`,
  inviteSubmit: "邀请",
  inviteSubmitting: "正在邀请…",
  inviteNoCandidates: "没有可选择的对象",
  inviteSuccessToast: (count) => `已成功邀请 ${count} 位成员`,
  inviteResultSummary: (invited, skipped) =>
    invited > 0
      ? `已成功邀请 ${invited} 项，另有 ${skipped} 项未能添加：`
      : `以下 ${skipped} 项未能添加：`,
  inviteSkippedHeading: "未能添加的原因",
  inviteSkipReasons: {
    user_privacy_restricted: "对方隐私设置不允许被拉入群组",
    privacy_restricted: "对方隐私设置不允许被拉入群组",
    premium_required: "对方仅允许 Premium 用户邀请",
    already_participant: "已在群组中",
    not_mutual_contact: "仅允许双向联系人邀请",
    user_kicked: "该用户已被移出此群组",
    user_banned: "该用户已被封禁",
    chat_admin_required: "缺少群组管理员权限",
    bots_too_much: "群内机器人数量已达上限",
  },
  forwardDialogTitle: "转发消息到",
  forwardTopicLabel: "目标话题",
  forwardTopicGeneral: "General（主话题）",
  forwardSubmit: "转发",
  forwardSubmitting: "正在转发…",
  forwardSuccessInline: (target) => `已转发到 ${target}`,
  forwardNoTargets: "没有可转发的目标会话",
  shareContactDialogTitle: (name) => `分享 ${name} 的名片`,
  shareContactSubmit: "分享名片",
  shareContactSubmitting: "正在分享…",
  shareContactSuccessInline: (target) => `已将联系人名片分享到 ${target}`,
  peerReportTitle: (name) => `举报 ${name}`,
  peerReportDescription: "举报会提交给 Telegram 审核，对方不会知道是谁举报的。",
  peerReportNoteLabel: "补充说明（可选）",
  peerReportNotePlaceholder: "补充更多上下文信息…",
  peerReportSubmit: "提交举报",
  peerReportSubmitting: "正在提交…",
  peerReportSuccessToast: "举报已提交",
  peerReportReasons: {
    spam: "垃圾信息或广告",
    violence: "暴力或危险内容",
    pornography: "色情内容",
    child_abuse: "涉及未成年人不当内容",
    copyright: "侵犯版权",
    fake: "冒充他人或虚假信息",
    other: "其他",
  },
  messageReportTitle: "举报消息",
  messageReportChooseFallback: "请选择举报原因",
  messageReportCommentLabel: "补充说明",
  messageReportCommentPlaceholder: "请输入具体说明…",
  messageReportCommentRequired: "此举报步骤需要填写说明后提交。",
  messageReportCommentOptional: "可留空或补充更多说明。",
  messageReportSubmit: "提交举报",
  messageReportSubmitting: "正在提交…",
  messageReportSuccess: "举报已提交，感谢反馈。",
  membershipJoinBtn: "加入",
  membershipJoiningBtn: "正在加入…",
  membershipRejoinBtn: "重新加入",
  membershipJoinedToast: "已加入会话",
  membershipRequestSentStatus: "已提交加入申请，等待管理员审批",
  membershipVerificationRequiredStatus: (botRef) =>
    `该群组需要前往 Telegram 官方客户端通过 ${botRef} 完成验证`,
  membershipVerificationBotFallback: "验证机器人",
  dialogOfflineNotice: "Telegram 上游连接已断开，请等待恢复连接后再提交。",
  errActionFailed: "操作失败，请稍后重试。",
  inspectorExpandBrowse: "展开浏览",
  inspectorCollapseBrowse: "收起展开",
  inspectorTabMedia: "媒体",
  inspectorTabFiles: "文件",
  inspectorTabLinks: "链接",
  inspectorTabVoice: "语音",
  inspectorTabPolls: "投票",
  inspectorTabGifs: "GIF",
  inspectorTabMusic: "音乐",
  sharedCountInexactHint: "估算数量",
  sharedScopeBotNotice: "仅包含 Bot 加入后收到的内容",
  sharedScopeOfflineNotice: "离线模式：仅显示本地缓存内容",
  sharedMediaSubAll: "全部",
  sharedMediaSubPhotos: "图片",
  sharedMediaSubVideos: "视频",
  sharedLocateInChat: "在聊天中定位",
  sharedFilterFilesPlaceholder: "搜索文件名…",
  sharedFilterLinksPlaceholder: "搜索链接或标题…",
  sharedEmpty: "暂无共享内容",
  sharedTableColFileName: "文件名",
  sharedTableColSize: "大小",
  sharedTableColSender: "发送者",
  sharedTableColDate: "日期",
  sharedTableColLinkTitle: "链接 / 标题",
  sharedTableColDurationTranscript: "时长 / 转写",
  sharedTableColTrackArtist: "曲目 / 艺术家",
  sharedTableColDuration: "时长",
  sharedTableColActions: "操作",
  sharedPollOpen: "进行中",
  sharedOpenLink: "打开链接",
  sharedDownloadFile: "下载文件",
  inChatSearchExitScope: "移除当前会话筛选，切换全局搜索",
  inChatSearchKeywordPlaceholder: "输入关键词…",
  inChatSearchFilterSender: "发送者",
  inChatSearchFilterAllSenders: "所有发送者",
  inChatSearchFilterType: "类型",
  inChatSearchFilterAllTypes: "全部",
  inChatSearchFilterPinned: "置顶",
  inChatSearchFilterMentions: "@我",
  inChatSearchEmptyPrompt: "输入关键词，或选择筛选条件搜索当前会话",
  inChatSearchSuggestSenders: "按成员筛选",
  inChatSearchNoHits: "没有匹配的消息",
  inChatSearchEmptyPageHasMore: "前几页暂未命中，仍有更早消息",
  inChatSearchContinueOlder: "继续查找更早消息",
  inChatSearchBackupNotice: "离线备份模式：仅支持关键词搜索",
  inChatSearchClearFilters: "清空筛选",
  inChatSearchLoadMore: "加载更多结果",
  inChatSearchKinds: {
    all: "全部",
    media: "媒体",
    photos: "图片",
    videos: "视频",
    files: "文件",
    links: "链接",
    voice: "语音",
    music: "音乐",
    gifs: "GIF",
    polls: "投票",
  },
  globalSearchLocalSessionsHeading: "会话",
  globalSearchLocalMessagesHeading: "本地消息",
  globalSearchPublicHeading: "公开发现 (@username)",
  globalSearchPublicJoinedBadge: "已加入",
  globalSearchPublicOpening: "正在打开预览…",
  globalSearchPublicEmpty: "未找到公开结果",
  transcribeAction: "转文字",
  transcribePending: "转写中...",
  transcribeTrialRemaining: (remaining) => `本周剩余 ${remaining} 次免费转写`,
  transcribeErrPremiumRequired: "需要 Telegram Premium 才能使用语音转写",
  transcribeErrQuotaExceeded: "本周免费语音转写次数已用完",
  transcribeErrGeneric: "语音转写失败，请稍后重试",
  newDirectChatAction: "新建私聊",
  newDirectChatPlaceholder: "输入姓名、@username 或 t.me 链接",
  newDirectChatLookup: (q) => `在 Telegram 中查找 ${q}`,
  newDirectChatNoContacts: "没有匹配的联系人",
  directorySearchPlaceholder: "搜索联系人",
  directorySectionOnline: "在线",
  directorySectionOther: "其他联系人",
  directorySectionBots: "机器人",
  directoryEmpty: "没有匹配的联系人",
  botViewScopeAction: "查看能力范围",
  botAccountScopeTitle: "Bot 能力范围",
  botCanDoHeading: "可以做",
  botCannotDoHeading: "Telegram 不向 Bot 提供",
  inChatSearchHitCounter: (currentIndex, total) =>
    currentIndex >= 0 ? `第 ${currentIndex + 1} 条，共 ${total} 条` : `${total} 条结果`,
  inChatSearchPrevHit: "上一条结果",
  inChatSearchNextHit: "下一条结果",
  inChatSearchMembersLoading: "正在加载群成员…",
  globalSearchContactsHeading: "联系人",
  inspectorTabMore: "更多",
  inspectorBotCommandsShowAll: (count) => `展开全部 ${count} 条命令`,
  inspectorBotCommandsCollapse: "收起命令",
  commentsViewInGroup: "在讨论组中查看",
  userProfileCommonGroups: (count) => `${count} 个共同群组`,
  userProfileViewProfile: "查看资料",
  clearSearchLabel: "清空搜索",
  transcribeHideAction: "收起文字",
  mediaImageUnavailable: "图片不可用",
  mediaImageRetry: "点击重试",
  voiceErrUnsupported: "当前系统版本不支持播放此 Ogg 语音，请升级系统或在官方客户端查看",
  voiceErrNetwork: "语音加载失败，请检查网络后重试",
  voiceErrDecode: "语音解码失败，请重试",
  voiceErrGeneric: "语音播放失败，请重试",
  voiceLoadingLabel: "正在加载语音…",
  videoNotePlayLabel: "播放视频消息",
  videoNotePauseLabel: "暂停视频消息",
  videoNoteMuteLabel: "静音",
  videoNoteUnmuteLabel: "取消静音",
  videoNoteErrGeneric: "视频消息播放失败，请重试",
  videoPlayFallbackLabel: "视频",
  actionCopyText: "复制文字",
  actionCopyMessageLink: "复制消息链接",
  actionDeleteMessage: "删除消息",
  confirmDeleteMessageTitle: "删除这条消息？",
  confirmDeleteMessageBody: "会同时为所有人删除，引用过它的回复会显示「原消息已删除」。",
  receiptSent: "已发送",
  receiptRead: "已读",
  pinnedBarViewAll: "查看全部置顶",
  openDiscussionGroup: "打开讨论组",
  composerBotPlaceholder: (username) => `以 @${username.replace(/^@+/, "")} 的身份回复…`,
  blockedUserFooter: (name) => `你已屏蔽 ${name}`,
  stoppedBotFooter: (name) => `${name} 已停用，不会再给你发消息`,
  restartBotBtn: "重启机器人",
  deletedAccountFooter: "对方的账号已注销，无法再发送消息",
  animatedStickerLabel: "动态贴纸",
  unreadNewMessagesDivider: "以下为新消息",
  jumpWindowLoading: "正在加载…",
  jumpWindowRetry: "重试",
  jumpWindowLoadFailedRetry: "加载失败",
  directoryFilterAll: "全部",
  directoryFilterContacts: "联系人",
  directoryFilterGroups: "群组",
  directoryFilterBots: "机器人",
  directorySectionContacts: "联系人",
  directorySectionGroups: "群组与频道",
  directoryLoadMore: "加载更多",
  directoryLoadingMore: "正在加载…",
};

export const enCopy: TelegramCopy = {
  noKitTitle: "This Channel view requires a newer version of Morning",
  noKitDesc: "window.morningKit runtime was not detected. Please upgrade Morning and reopen this Telegram channel view.",
  accountUser: "Personal",
  accountBot: "Bot",
  tabChats: "Chats",
  tabDirectory: "Contacts",
  tabSearch: "Search",
  filterSessions: "Search chats, @username, or messages",
  filterObserved: "Search chats or messages",
  filterTopics: "Filter topics",
  folderAll: "All",
  folderUnread: "Unread",
  botFilterAll: "All",
  botFilterPrivate: "Direct",
  botFilterGroup: "Groups",
  sectionPinned: "Pinned",
  sectionChats: "Chats",
  sectionTopics: "Topics",
  sectionArchived: "Archived Chats",
  backToChats: "All chats",
  topicGeneral: "General",
  topicOpen: "Open",
  topicClosed: "Closed",
  topicClosedNotice: "This topic is closed and cannot accept new messages.",
  topicNoReplies: "No replies yet",
  topicsCount: (count) => `${count.toLocaleString("en-US")} ${count === 1 ? "topic" : "topics"}`,
  groupDetailsAction: "Group details",
  pinnedLabel: "Pinned",
  botObservedFooter: (count) =>
    `${count} observed ${count === 1 ? "chat" : "chats"}. Bots only see messages received after joining.`,
  membersCount: (count) => `${count.toLocaleString("en-US")} ${count === 1 ? "member" : "members"}`,
  subscribersCount: (count) =>
    `${count.toLocaleString("en-US")} ${count === 1 ? "subscriber" : "subscribers"}`,
  repliesCount: (count) => `${count.toLocaleString("en-US")} ${count === 1 ? "reply" : "replies"}`,
  readonlyChannel: "Read-only Channel",
  readonlyChannelFooter: "Read-only broadcast channel · Only administrators can post",
  backupBadge: "Backup",
  backupBanner: "Viewing local backup (read-only). Daemon is offline and write actions are disabled.",
  connectingBanner: "Connecting to Telegram…",
  reconnectingBanner: "Connection lost, reconnecting…",
  floodWaitBanner: (countdown) => `Telegram rate limit active. Expected recovery in ${countdown}; local history remains readable.`,
  authExpiredBanner: "Telegram session expired. Local history remains read-only.",
  frozenBanner: "This account is restricted (FROZEN). Write actions are paused.",
  webhookConflictBanner: "External Webhook conflict detected. Bot polling is paused.",
  proxyErrorBanner: "Global proxy error. Telegram connection is interrupted.",
  openAdminAction: "Open Admin →",
  privacyModeBanner: "Privacy Mode enabled: in groups, this Bot only receives /commands, @mentions, and replies.",
  privacyModeGuide: "Setup guide",
  dismissNotice: "Dismiss notice",
  actionSearch: "Search",
  actionDetails: "Details",
  actionRefresh: "Refresh",
  historySyncedTo: (timeText) => `Local history synced back to ${timeText}`,
  historyNoEarlierLocal: "No earlier local history yet",
  historyComplete: "Full conversation history synced",
  historyBackfill: "Backfill earlier history",
  historyBackfilling: "Backfilling history…",
  directorySyncingNotice: "Syncing chats and group details…",
  autoLoadingHistory: "Loading recent history…",
  historyLoadMoreLocal: "Load earlier messages",
  historyLoadingMore: "Loading earlier messages…",
  historyPausedFlood: (sec) => `Backfill paused by rate limit (retry in ${sec}s)`,
  botHistoryNote: "Bots only keep messages observed after connecting and cannot fetch earlier history.",
  loadMoreSessions: "Load more chats",
  loadingMoreSessions: "Loading more chats…",
  sessionLoadError: "Unable to load this conversation. Please retry.",
  uploadFailed: "Upload failed",
  uploadRetry: "Retry",
  uploadErrorBlocksSend: "Remove or retry failed attachments before sending.",
  searchErrorPrefix: "Search failed",
  selectConversation: "Select a conversation",
  selectConversationHint: "Supports personal folders, Forum topics, broadcast discussions, and adaptive Bot view.",
  noMessages: "No messages yet",
  noSessions: "No matching chats",
  youBadge: "You",
  editedLabel: "edited",
  forwardedFrom: (name) => `Forwarded from ${name}`,
  replyAction: "Reply",
  editAction: "Edit",
  deleteAction: "Delete",
  reactAction: "Add reaction",
  reactionMore: "More reactions",
  reactionPickerAllTitle: "Telegram Reactions (73)",
  emojiCatFrequent: "Frequent",
  emojiCatSmileys: "Smileys",
  emojiCatGestures: "Gestures",
  emojiCatSymbols: "Symbols",
  copyCode: "Copy code",
  copiedToast: "Copied to clipboard",
  spoilerReveal: "Spoiler · Click to reveal",
  spoilerHide: "Hide spoiler",
  mediaSpoilerLabel: "Spoiler media · Click to reveal",
  transcriptLabel: "Transcript",
  botKeyboardNote: "Callback buttons are clicked by group members in Telegram; daemon answers automatically.",
  viewsCount: (count) => `${count} views`,
  forwardsCount: (count) => `${count} forwards`,
  postAuthorLabel: (author) => `Signed ${author}`,
  commentsButton: (count) => `${count.toLocaleString("en-US")} ${count === 1 ? "comment" : "comments"}`,
  commentsDrawerTitle: "Discussion Comments",
  commentsLinkedTo: (groupLabel) => `Linked to ${groupLabel}`,
  commentsLoading: "Loading comments…",
  commentsLoadMore: "Load more comments",
  commentsLoadingMore: "Loading more comments…",
  commentsUnavailable: "post.comments tool is not available for this account.",
  commentsEmpty: "No comments yet.",
  commentPlaceholder: "Write a comment…",
  commentSend: "Send comment",
  pollAnonymous: "Anonymous poll",
  pollPublic: "Public poll",
  pollSingle: "Single choice",
  pollQuiz: "Quiz",
  pollMulti: "Multiple choice",
  pollClosed: "Closed",
  pollOptionVotes: (count) => `${count.toLocaleString("en-US")} ${count === 1 ? "vote" : "votes"}`,
  pollVoters: (count) => `${count.toLocaleString("en-US")} ${count === 1 ? "vote" : "votes"}`,
  pollYouVoted: "You voted",
  pollSubmitVote: "Submit vote",
  pollSubmitting: "Submitting…",
  pollRetractVote: "Retract vote",
  composerPlaceholder: (target) => `Message ${target}`,
  composerEditBanner: "Editing message",
  composerReplyBanner: (sender) => `Replying to ${sender}`,
  composerAttach: "Attach file",
  composerEmoji: "Insert emoji",
  composerCommandsMenu: "Bot commands menu",
  composerBotCommandsSubnote: "Configured Bot commands · click to insert",
  composerFormatMenu: "Text formatting",
  composerHtmlModeLabel: "HTML formatting on",
  composerHtmlModeOff: "Switch back to plain text",
  formatBold: "Bold",
  formatItalic: "Italic",
  formatStrike: "Strikethrough",
  formatInlineCode: "Inline code",
  formatCodeBlock: "Code block",
  formatSpoiler: "Spoiler",
  formatQuote: "Quote",
  composerSend: "Send",
  composerSaveEdit: "Save",
  composerCancel: "Cancel",
  composerHint: "Enter to send · Shift + Enter for newline",
  slashCommandsLabel: "Bot slash commands",
  mentionAutocompleteLabel: "Mention members",
  detailsTitle: "Chat & Account Details",
  detailFieldName: "Name",
  detailFieldUsername: "Username",
  detailFieldType: "Type",
  detailFieldMembers: "Members",
  detailFieldDC: "DC",
  detailFieldSyncedTo: "Synced to",
  chatTypeLabels: {
    private: "Private",
    bot: "Bot",
    group: "Group",
    supergroup: "Supergroup",
    channel: "Channel",
  },
  botScopeHeading: "Bot Capabilities & Visibility",
  botCanReceiveAll: "Privacy Mode disabled: receives all group messages, /commands, @mentions, and replies.",
  botPrivacyOnlyCommands: "Privacy Mode enabled: only receives /commands, @mentions, and replies; no prior history or delete events.",
  botCapDirectMessages: "All direct messages",
  botCapGroupCommands: (handle) => `Group ${handle} & /commands`,
  botCapReplies: "Replies to this Bot",
  botCapAllGroupMessages: (canReadAll) =>
    canReadAll
      ? "All group messages (Privacy Mode off)"
      : "All group messages (requires Privacy Mode off)",
  botCapHistoryBackfill: "Earlier message history backfill",
  botCapDirectoryFolders: "Contacts & chat folders",
  botLimitsHeading: "File Size Limits (Bot API HTTPS)",
  botLimitDownload: "Download limit",
  botLimitPhoto: "Photo upload",
  botLimitUpload: "Other uploads",
  botCommandsHeading: "Configured Commands",
  botCommandsHint: "Sent by members to trigger the Bot. Configure via @BotFather.",
  sessionInfoHeading: "Conversation Info",
  manageTelegram: "Manage Telegram",
  directoryContacts: "Contacts",
  directoryGroups: "Groups & Channels",
  peerResolvePlaceholder: "Enter @username, t.me/… or phone",
  peerResolveSubmit: "Open",
  searchPlaceholder: "Search all messages…",
  searchInSessionPlaceholder: "Search in this chat…",
  searchEmpty: "No matching messages",
  closeLabel: "Close",
  deleteConfirm: "Delete this message?",
  loading: "Loading…",
  errSendMessage: "Failed to send message",
  errEditMessage: "Failed to edit message",
  errDeleteMessage: "Failed to delete message",
  errReact: "Failed to react",
  errBackfillPersonalOnly: "Backfill is only supported for personal accounts.",
  errBackfillHistory: "Failed to backfill history",
  errCallback: "Callback failed",
  errVotePoll: "Failed to submit vote",
  errSendComment: "Failed to send comment",
  errLoadComments: "Failed to load comments",
  errPeerResolve: "Peer resolve failed",
  userProfileTitle: "User Profile",
  userProfilePhone: "Phone",
  userProfileBio: "Bio",
  userProfileSendMessage: "Send Message",
  userProfileOpeningChat: "Opening chat…",
  userProfileAdditionalHandles: "Other usernames",
  deletedAccountLabel: "Deleted",
  contactBadge: "Contact",
  replyOriginalDeleted: "Original message deleted",
  quoteOriginalDeletedNote: "Original message deleted; excerpt preserved",
  replyJumpLabel: "Jump to original message",
  replyMediaPhoto: "[Photo]",
  replyMediaVideo: "[Video]",
  replyMediaVideoNote: "[Video message]",
  replyMediaVoice: "[Voice message]",
  replyMediaFile: "[File]",
  replyMediaPoll: "[Poll]",
  replyMediaGif: "[GIF]",
  replyMediaSticker: "[Sticker]",
  quoteSelectionAction: "Quote selection",
  copySelectionAction: "Copy",
  composerQuoteBanner: (sender) => `Quoting ${sender}`,
  jumpWindowBanner: "Viewing jumped message context",
  jumpWindowLoadOlder: "Load older context",
  jumpWindowLoadNewer: "Load newer context",
  jumpWindowLoadingMore: "Loading context…",
  jumpWindowOfflineBoundary: "Reached local offline boundary. Reconnect to load additional context.",
  jumpWindowTargetDeleted: "The referenced message was deleted.",
  jumpWindowTargetNotFound: "Target message not found; it may have been deleted or not yet synced.",
  jumpWindowLoadError: "Unable to load message context. Please retry.",
  returnToPreviousPosition: "Back to previous position",
  jumpToLatest: "Jump to latest",
  emptyDirectChatHint: "No messages yet. Send the first message and this chat will appear in your list.",
  membershipPreviewFooter: "Previewing this public chat (read-only until joined).",
  membershipLeftPublicFooter: "You left this chat. Saved history is read-only.",
  membershipLeftPrivateFooter: "You left this chat. Saved history is read-only; rejoining requires a new invite link.",
  membershipLeftBotFooter: "The Bot has left this group and must be re-invited by a group admin.",
  errPeerHashUnavailable: "Unable to resolve this user's Telegram access hash. Try from a recent message or start the chat in the official Telegram app.",
  errOpenSession: "Failed to open direct chat. Please retry.",
  errOpenSessionReadOnly: "Cannot create a new direct chat while read-only or offline.",
  userProfileViewFull: "View Full Profile",
  inspectorBack: "Back",
  inspectorTitleUser: "Profile",
  inspectorTitleBot: "Bot Profile",
  inspectorTitleGroup: "Group Info",
  inspectorTitleChannel: "Channel Info",
  inspectorRefresh: "Refresh profile",
  inspectorOpenChat: "Open Chat",
  inspectorOpenGroup: "Open Group",
  inspectorOpenChannel: "Open Channel",
  inspectorOnlineCount: (count) => `${count.toLocaleString("en-US")} online`,
  inspectorStatusMuted: "Muted",
  inspectorStatusBlocked: "Blocked",
  inspectorStatusLeft: "Left",
  inspectorStatusPreview: "Preview",
  inspectorFieldAnnouncement: "Description",
  inspectorFieldInviteLink: "Invite Link",
  inspectorFieldLinkedDiscussion: "Discussion",
  inspectorFieldLinkedChannel: "Linked Channel",
  inspectorFieldBoosts: "Boosts",
  inspectorBoostLevel: (level) => `Level ${level}`,
  inspectorBotPrivacyHeading: "Group Privacy Mode",
  inspectorBotPrivacyCommandsOnly: "Commands only",
  inspectorBotPrivacyAllMessages: "All group messages",
  inspectorBotPrivacyUnknown: "Unknown",
  inspectorBotCanJoinGroups: "Can join groups",
  inspectorBotCannotJoinGroups: "Cannot join groups",
  inspectorTabMembers: "Members",
  inspectorTabCommonGroups: "Common Groups",
  inspectorMembersSearchPlaceholder: "Search members",
  inspectorMembersFilterAll: "All",
  inspectorMembersFilterAdmins: "Admins",
  inspectorMembersFilterBots: "Bots",
  inspectorMembersRoleOwner: "Owner",
  inspectorMembersRoleAdmin: "Admin",
  inspectorMembersHidden: "Member list is hidden",
  inspectorMembersEmpty: "No matching members",
  inspectorMembersScopeNotice: "Bot permission limit: only group administrators can be listed",
  inspectorMembersBotAdminsNote: (total) =>
    total > 0
      ? `${total.toLocaleString("en-US")} total members. Telegram only allows Bots to list admins.`
      : "Telegram only allows Bots to list admins.",
  inspectorCommonGroupsEmpty: "No common groups",
  inspectorLoadMore: "Load more",
  inspectorLoadingMore: "Loading…",
  inspectorCopyIdLabel: "Copy numeric ID",
  pinnedBarSingle: "Pinned message",
  pinnedBarCounter: (current, total) => `Pinned ${current}/${total}`,
  pinnedBarCounterCapped: (current, reachable, total) => `Pinned ${current}/${reachable} (${total} total)`,
  pinnedBarPrev: "Previous pinned message",
  pinnedBarNext: "Next pinned message",
  pinnedBarJumpLabel: "Jump to pinned message",
  directoryOnlineCount: (count) => `${count} online`,
  actionMore: "More actions",
  actionMute: "Mute",
  actionUnmute: "Unmute",
  mute1Hour: "1 hour",
  mute8Hours: "8 hours",
  mute24Hours: "24 hours",
  muteForever: "Mute forever",
  muteToastSuccess: (label) => `Muted (${label})`,
  unmuteToastSuccess: "Notifications unmuted",
  actionAddContact: "Add to Contacts",
  actionDeleteContact: "Delete Contact",
  confirmDeleteContactTitle: (name) => `Delete contact ${name}?`,
  confirmDeleteContactBody: "Chat history will remain locally. They will not be notified.",
  contactAddedToast: (name) => `Added ${name} to contacts`,
  contactDeletedToast: "Contact deleted",
  actionShareContact: "Share Contact Card",
  actionAddToGroup: "Add to Group",
  actionInviteMembers: "Invite Members",
  actionCopyLink: "Copy Link",
  actionCopyPublicLink: "Copy Public Link",
  actionCopyInviteLink: "Copy Invite Link",
  actionBlockUser: "Block User",
  actionUnblockUser: "Unblock User",
  confirmBlockUserTitle: (name) => `Block ${name}?`,
  confirmBlockUserBody: "They will no longer be able to message you or see your online status.",
  userBlockedToast: "User blocked",
  userUnblockedToast: "User unblocked",
  actionStopBlockBot: "Stop & Block Bot",
  actionUnblockRestartBot: "Unblock & Restart Bot",
  confirmStopBotTitle: (name) => `Stop & block ${name}?`,
  confirmStopBotBody: "It will stop sending you messages. You can unblock and restart it anytime.",
  botStoppedToast: "Bot stopped and blocked",
  botRestartedToast: "Bot unblocked and restarted",
  actionReportUser: "Report User",
  actionReportBot: "Report Bot",
  actionReportGroup: "Report Group",
  actionReportChannel: "Report Channel",
  actionLeaveGroup: "Leave Group",
  actionLeaveChannel: "Leave Channel",
  confirmLeaveGroupTitle: (name) => `Leave ${name}?`,
  confirmLeaveChannelTitle: (name) => `Leave ${name}?`,
  confirmLeavePublicBody: "Local history will be preserved. You can rejoin via its public link.",
  confirmLeavePrivateBody: "Local history will be preserved, but rejoining requires a new invite link.",
  confirmLeaveBotBody: "Local history will be preserved. Bots cannot rejoin on their own and must be re-invited by a group admin.",
  confirmLeaveChannelBody: "Local history will be preserved and you will stop receiving new posts.",
  leftGroupToast: "Left group",
  leftChannelToast: "Left channel",
  actionPinMessage: "Pin",
  actionUnpinMessage: "Unpin",
  actionForwardMessage: "Forward",
  actionReportMessage: "Report Message",
  pinnedBarUnpin: "Unpin message",
  messagePinnedToast: "Message pinned",
  messageUnpinnedToast: "Message unpinned",
  dialogCancel: "Cancel",
  dialogClose: "Close",
  dialogBack: "Back",
  dialogRetry: "Retry",
  dialogSearchPlaceholder: "Search name or @username",
  inviteMembersTitle: (name) => `Invite members to ${name}`,
  addPeerToGroupsTitle: (name) => `Add ${name} to group`,
  inviteSubmit: "Invite",
  inviteSubmitting: "Inviting…",
  inviteNoCandidates: "No selectable items",
  inviteSuccessToast: (count) => `Invited ${count} member(s)`,
  inviteResultSummary: (invited, skipped) =>
    invited > 0
      ? `Invited ${invited}, skipped ${skipped}:`
      : `Could not add ${skipped} item(s):`,
  inviteSkippedHeading: "Skipped reasons",
  inviteSkipReasons: {
    user_privacy_restricted: "Restricted by user's privacy settings",
    privacy_restricted: "Restricted by user's privacy settings",
    premium_required: "User only accepts invites from Premium accounts",
    already_participant: "Already in group",
    not_mutual_contact: "Only mutual contacts can invite this user",
    user_kicked: "User was removed from this group",
    user_banned: "User is banned in this group",
    chat_admin_required: "Group admin permission required",
    bots_too_much: "Group bot limit reached",
  },
  forwardDialogTitle: "Forward to",
  forwardTopicLabel: "Target topic",
  forwardTopicGeneral: "General",
  forwardSubmit: "Forward",
  forwardSubmitting: "Forwarding…",
  forwardSuccessInline: (target) => `Forwarded to ${target}`,
  forwardNoTargets: "No writable target chats",
  shareContactDialogTitle: (name) => `Share ${name}'s contact`,
  shareContactSubmit: "Share Contact",
  shareContactSubmitting: "Sharing…",
  shareContactSuccessInline: (target) => `Shared contact card to ${target}`,
  peerReportTitle: (name) => `Report ${name}`,
  peerReportDescription: "Reports are reviewed by Telegram. The reported peer will not be notified.",
  peerReportNoteLabel: "Note (optional)",
  peerReportNotePlaceholder: "Add additional details…",
  peerReportSubmit: "Submit Report",
  peerReportSubmitting: "Submitting…",
  peerReportSuccessToast: "Report submitted",
  peerReportReasons: {
    spam: "Spam",
    violence: "Violence",
    pornography: "Pornography",
    child_abuse: "Child abuse",
    copyright: "Copyright",
    fake: "Fake / Impersonation",
    other: "Other",
  },
  messageReportTitle: "Report Message",
  messageReportChooseFallback: "Select a reason",
  messageReportCommentLabel: "Comment",
  messageReportCommentPlaceholder: "Describe the issue…",
  messageReportCommentRequired: "A comment is required to submit this report.",
  messageReportCommentOptional: "Optional comment.",
  messageReportSubmit: "Submit Report",
  messageReportSubmitting: "Submitting…",
  messageReportSuccess: "Report submitted. Thank you.",
  membershipJoinBtn: "Join",
  membershipJoiningBtn: "Joining…",
  membershipRejoinBtn: "Rejoin",
  membershipJoinedToast: "Joined chat",
  membershipRequestSentStatus: "Join request sent. Waiting for admin approval.",
  membershipVerificationRequiredStatus: (botRef) =>
    `Please verify via ${botRef} in the official Telegram client to join this group.`,
  membershipVerificationBotFallback: "verification bot",
  dialogOfflineNotice: "Telegram upstream connection is offline. Wait until reconnected before submitting.",
  errActionFailed: "Action failed. Please try again.",
  inspectorExpandBrowse: "Expand browse",
  inspectorCollapseBrowse: "Collapse browse",
  inspectorTabMedia: "Media",
  inspectorTabFiles: "Files",
  inspectorTabLinks: "Links",
  inspectorTabVoice: "Voice",
  inspectorTabPolls: "Polls",
  inspectorTabGifs: "GIFs",
  inspectorTabMusic: "Music",
  sharedCountInexactHint: "Approximate count",
  sharedScopeBotNotice: "Only includes messages received after the Bot joined",
  sharedScopeOfflineNotice: "Offline mode: showing locally cached items only",
  sharedMediaSubAll: "All",
  sharedMediaSubPhotos: "Photos",
  sharedMediaSubVideos: "Videos",
  sharedLocateInChat: "Locate in chat",
  sharedFilterFilesPlaceholder: "Filter files…",
  sharedFilterLinksPlaceholder: "Filter links…",
  sharedEmpty: "No shared items",
  sharedTableColFileName: "Filename",
  sharedTableColSize: "Size",
  sharedTableColSender: "Sender",
  sharedTableColDate: "Date",
  sharedTableColLinkTitle: "URL / Title",
  sharedTableColDurationTranscript: "Duration / Transcript",
  sharedTableColTrackArtist: "Title / Artist",
  sharedTableColDuration: "Duration",
  sharedTableColActions: "Actions",
  sharedPollOpen: "Open",
  sharedOpenLink: "Open link",
  sharedDownloadFile: "Download file",
  inChatSearchExitScope: "Remove chat scope and switch to global search",
  inChatSearchKeywordPlaceholder: "Keywords…",
  inChatSearchFilterSender: "Sender",
  inChatSearchFilterAllSenders: "All senders",
  inChatSearchFilterType: "Type",
  inChatSearchFilterAllTypes: "All",
  inChatSearchFilterPinned: "Pinned",
  inChatSearchFilterMentions: "@Me",
  inChatSearchEmptyPrompt: "Type keywords or pick a filter to search this chat",
  inChatSearchSuggestSenders: "Filter by sender",
  inChatSearchNoHits: "No matching messages",
  inChatSearchEmptyPageHasMore: "No matches in recent pages yet; older messages remain",
  inChatSearchContinueOlder: "Search older messages",
  inChatSearchBackupNotice: "Backup mode: keyword search only",
  inChatSearchClearFilters: "Clear filters",
  inChatSearchLoadMore: "Load more results",
  inChatSearchKinds: {
    all: "All",
    media: "Media",
    photos: "Photos",
    videos: "Videos",
    files: "Files",
    links: "Links",
    voice: "Voice",
    music: "Music",
    gifs: "GIF",
    polls: "Polls",
  },
  globalSearchLocalSessionsHeading: "Chats",
  globalSearchLocalMessagesHeading: "Messages",
  globalSearchPublicHeading: "Public Discovery (@username)",
  globalSearchPublicJoinedBadge: "Joined",
  globalSearchPublicOpening: "Opening preview…",
  globalSearchPublicEmpty: "No public peers found",
  transcribeAction: "Transcribe",
  transcribePending: "Transcribing...",
  transcribeTrialRemaining: (remaining) => `${remaining} free weekly transcriptions left`,
  transcribeErrPremiumRequired: "Telegram Premium is required for voice transcription",
  transcribeErrQuotaExceeded: "Weekly free voice transcription quota exceeded",
  transcribeErrGeneric: "Voice transcription failed. Please retry.",
  newDirectChatAction: "New direct chat",
  newDirectChatPlaceholder: "Name, @username, or t.me link",
  newDirectChatLookup: (q) => `Find ${q} on Telegram`,
  newDirectChatNoContacts: "No matching contacts",
  directorySearchPlaceholder: "Search contacts",
  directorySectionOnline: "Online",
  directorySectionOther: "Other contacts",
  directorySectionBots: "Bots",
  directoryEmpty: "No matching contacts",
  botViewScopeAction: "View capabilities",
  botAccountScopeTitle: "Bot Capabilities",
  botCanDoHeading: "Can do",
  botCannotDoHeading: "Not available to Bots",
  inChatSearchHitCounter: (currentIndex, total) =>
    currentIndex >= 0 ? `${currentIndex + 1} of ${total}` : `${total} results`,
  inChatSearchPrevHit: "Previous result",
  inChatSearchNextHit: "Next result",
  inChatSearchMembersLoading: "Loading group members…",
  globalSearchContactsHeading: "Contacts",
  inspectorTabMore: "More",
  inspectorBotCommandsShowAll: (count) => `Show all ${count} commands`,
  inspectorBotCommandsCollapse: "Collapse commands",
  commentsViewInGroup: "View in discussion",
  userProfileCommonGroups: (count) => `${count} common ${count === 1 ? "group" : "groups"}`,
  userProfileViewProfile: "View Profile",
  clearSearchLabel: "Clear search",
  transcribeHideAction: "Hide text",
  mediaImageUnavailable: "Image unavailable",
  mediaImageRetry: "Click to retry",
  voiceErrUnsupported: "This OS version cannot play Ogg/Opus voice messages directly",
  voiceErrNetwork: "Failed to load voice message. Check your connection and retry.",
  voiceErrDecode: "Failed to decode voice message. Please retry.",
  voiceErrGeneric: "Voice playback failed. Please retry.",
  voiceLoadingLabel: "Loading voice…",
  videoNotePlayLabel: "Play video message",
  videoNotePauseLabel: "Pause video message",
  videoNoteMuteLabel: "Mute",
  videoNoteUnmuteLabel: "Unmute",
  videoNoteErrGeneric: "Video message playback failed. Please retry.",
  videoPlayFallbackLabel: "Video",
  actionCopyText: "Copy text",
  actionCopyMessageLink: "Copy message link",
  actionDeleteMessage: "Delete message",
  confirmDeleteMessageTitle: "Delete this message?",
  confirmDeleteMessageBody: "This will delete the message for everyone. Replies referencing it will show \"Original message deleted\".",
  receiptSent: "Sent",
  receiptRead: "Read",
  pinnedBarViewAll: "View all pinned",
  openDiscussionGroup: "Open discussion",
  composerBotPlaceholder: (username) => `Reply as @${username.replace(/^@+/, "")}…`,
  blockedUserFooter: (name) => `You blocked ${name}`,
  stoppedBotFooter: (name) => `${name} is stopped and will not message you`,
  restartBotBtn: "Restart Bot",
  deletedAccountFooter: "This account was deleted and can no longer receive messages",
  animatedStickerLabel: "Animated sticker",
  unreadNewMessagesDivider: "New messages",
  jumpWindowLoading: "Loading…",
  jumpWindowRetry: "Retry",
  jumpWindowLoadFailedRetry: "Failed to load",
  directoryFilterAll: "All",
  directoryFilterContacts: "Contacts",
  directoryFilterGroups: "Groups",
  directoryFilterBots: "Bots",
  directorySectionContacts: "Contacts",
  directorySectionGroups: "Groups & Channels",
  directoryLoadMore: "Load more",
  directoryLoadingMore: "Loading…",
};

export function getCopy(locale: "zh-Hans" | "en"): TelegramCopy {
  return locale === "zh-Hans" ? zhCopy : enCopy;
}
