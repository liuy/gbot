/*

 * Trimmed vendored copy of the Microsoft Windows SDK header propkey.h.

 * Source: Windows SDK 10.0.16299.0 (hand-written SDK header); original install path:

 * "C:\Program Files (x86)\Windows Kits\10\Include\10.0.16299.0\um\propkey.h".

 * Trimmed for pkg/cua/uia-gen, which parses this file with line-content

 * regexes only (no line positions). Kept content (the generator's

 * consumption set):

 * (the PKEY_AppUserModel_ID DEFINE_PROPERTYKEY and its INIT_ macro only)

 * Everything else was deleted as whole blocks (interface guard blocks,

 * coclass DECLSPEC_UUID entries, DEFINE_GUID/DEFINE_PROPERTYKEY entries);

 * no kept line was modified, so regenerating with

 * pkg/cua/uia-gen over this trimmed copy yields byte-identical output to

 * the untrimmed header. Re-obtain the full original from the SDK path

 * above or this file's git history (parent of the commit that added

 * this provenance header).

 */


#pragma once
//===========================================================================
//
// Copyright (c) Microsoft Corporation. All rights reserved.
//
//===========================================================================

#ifndef _INC_PROPKEY
#define _INC_PROPKEY

#ifndef DEFINE_API_PKEY
#define DEFINE_API_PKEY(name, managed_name, l, w1, w2, b1, b2, b3, b4, b5, b6, b7, b8, pid) \
        DEFINE_PROPERTYKEY(name, l, w1, w2, b1, b2, b3, b4, b5, b6, b7, b8, pid)
#endif


#include <propkeydef.h>

#ifndef _WIN32_IE
#define _WIN32_IE 0x0501
#else
#if (_WIN32_IE < 0x0400) && defined(_WIN32_WINNT) && (_WIN32_WINNT >= 0x0500)
#error _WIN32_IE setting conflicts with _WIN32_WINNT setting
#endif
#endif


//-----------------------------------------------------------------------------
// Audio properties


// Possible discrete values for PKEY_Audio_ChannelCount are:
#define AUDIO_CHANNELCOUNT_MONO             1ul
#define AUDIO_CHANNELCOUNT_STEREO           2ul










//-----------------------------------------------------------------------------
// Calendar properties














// Possible discrete values for PKEY_Calendar_ResponseStatus are:
#define CALENDAR_RESPONSESTATUS_NONE        0u
#define CALENDAR_RESPONSESTATUS_ORGANIZED   1u
#define CALENDAR_RESPONSESTATUS_TENTATIVE   2u
#define CALENDAR_RESPONSESTATUS_ACCEPTED    3u
#define CALENDAR_RESPONSESTATUS_DECLINED    4u
#define CALENDAR_RESPONSESTATUS_NOTRESPONDED 5u


// Possible discrete values for PKEY_Calendar_ShowTimeAs are:
#define CALENDAR_SHOWTIMEAS_FREE            0u
#define CALENDAR_SHOWTIMEAS_TENTATIVE       1u
#define CALENDAR_SHOWTIMEAS_BUSY            2u
#define CALENDAR_SHOWTIMEAS_OOF             3u


//-----------------------------------------------------------------------------
// Communication properties




// Possible discrete values for PKEY_Communication_Direction are:
#define COMMUNICATION_DIRECTION_UNKNOWN     0u
#define COMMUNICATION_DIRECTION_INCOMING    1u
#define COMMUNICATION_DIRECTION_OUTGOING    2u







// Possible discrete values for PKEY_Communication_TaskStatus are:
#define TASKSTATUS_NOTSTARTED               0u
#define TASKSTATUS_INPROGRESS               1u
#define TASKSTATUS_COMPLETE                 2u
#define TASKSTATUS_WAITING                  3u
#define TASKSTATUS_DEFERRED                 4u


//-----------------------------------------------------------------------------
// Computer properties


//-----------------------------------------------------------------------------
// Contact properties


























































// Possible discrete values for PKEY_Contact_GenderValue are:
#define GENDERVALUE_UNSPECIFIED             0u
#define GENDERVALUE_FEMALE                  1u
#define GENDERVALUE_MALE                    2u








































































































//-----------------------------------------------------------------------------
// Core properties



















// Possible discrete values for PKEY_CreatorOpenWithUIOptions are:
#define CREATOROPENWITHUIOPTION_HIDDEN      0ul
#define CREATOROPENWITHUIOPTION_VISIBLE     1ul










// Possible discrete values for PKEY_DefaultSaveLocationDisplay are:
#define ISDEFAULTSAVE_NONE                  0ul
#define ISDEFAULTSAVE_OWNER                 1ul
#define ISDEFAULTSAVE_NONOWNER              2ul
#define ISDEFAULTSAVE_BOTH                  3ul












// Possible discrete values for PKEY_FileOfflineAvailabilityStatus are:
#define FILEOFFLINEAVAILABILITYSTATUS_NOTAVAILABLEOFFLINE 0ul
#define FILEOFFLINEAVAILABILITYSTATUS_PARTIAL 1ul
#define FILEOFFLINEAVAILABILITYSTATUS_COMPLETE 2ul
#define FILEOFFLINEAVAILABILITYSTATUS_COMPLETE_PINNED 3ul
#define FILEOFFLINEAVAILABILITYSTATUS_EXCLUDED 4ul
#define FILEOFFLINEAVAILABILITYSTATUS_FOLDER_EMPTY 5ul






// Possible discrete values for PKEY_FlagColor are:
#define FLAGCOLOR_PURPLE                    1u
#define FLAGCOLOR_ORANGE                    2u
#define FLAGCOLOR_GREEN                     3u
#define FLAGCOLOR_YELLOW                    4u
#define FLAGCOLOR_BLUE                      5u
#define FLAGCOLOR_RED                       6u



// Possible discrete values for PKEY_FlagStatus are:
#define FLAGSTATUS_NOTFLAGGED               0l
#define FLAGSTATUS_COMPLETED                1l
#define FLAGSTATUS_FOLLOWUP                 2l


























// Possible range of values for PKEY_Importance are:
#define IMPORTANCE_LOW_MIN                  0l
#define IMPORTANCE_LOW_SET                  1l
#define IMPORTANCE_LOW_MAX                  1l

#define IMPORTANCE_NORMAL_MIN               2l
#define IMPORTANCE_NORMAL_SET               3l
#define IMPORTANCE_NORMAL_MAX               4l

#define IMPORTANCE_HIGH_MIN                 5l
#define IMPORTANCE_HIGH_SET                 5l
#define IMPORTANCE_HIGH_MAX                 5l





































// Possible discrete values for PKEY_Kind are:
#define KIND_CALENDAR                       L"calendar"
#define KIND_COMMUNICATION                  L"communication"
#define KIND_CONTACT                        L"contact"
#define KIND_DOCUMENT                       L"document"
#define KIND_EMAIL                          L"email"
#define KIND_FEED                           L"feed"
#define KIND_FOLDER                         L"folder"
#define KIND_GAME                           L"game"
#define KIND_INSTANTMESSAGE                 L"instantmessage"
#define KIND_JOURNAL                        L"journal"
#define KIND_LINK                           L"link"
#define KIND_MOVIE                          L"movie"
#define KIND_MUSIC                          L"music"
#define KIND_NOTE                           L"note"
#define KIND_PICTURE                        L"picture"
#define KIND_PLAYLIST                       L"playlist"
#define KIND_PROGRAM                        L"program"
#define KIND_RECORDEDTV                     L"recordedtv"
#define KIND_SEARCHFOLDER                   L"searchfolder"
#define KIND_TASK                           L"task"
#define KIND_VIDEO                          L"video"
#define KIND_WEBHISTORY                     L"webhistory"
#define KIND_UNKNOWN                        L"unknown"












// Possible discrete values for PKEY_OfflineAvailability are:
#define OFFLINEAVAILABILITY_NOT_AVAILABLE   0ul
#define OFFLINEAVAILABILITY_AVAILABLE       1ul
#define OFFLINEAVAILABILITY_ALWAYS_AVAILABLE 2ul


// Possible discrete values for PKEY_OfflineStatus are:
#define OFFLINESTATUS_ONLINE                0ul
#define OFFLINESTATUS_OFFLINE               1ul
#define OFFLINESTATUS_OFFLINE_FORCED        2ul
#define OFFLINESTATUS_OFFLINE_SLOW          3ul
#define OFFLINESTATUS_OFFLINE_ERROR         4ul
#define OFFLINESTATUS_OFFLINE_ITEM_VERSION_CONFLICT 5ul
#define OFFLINESTATUS_OFFLINE_SUSPENDED     6ul










// For the enumerated values of PKEY_PerceivedType, see the PERCEIVED_TYPE_* values in shtypes.idl.



// Possible discrete values for PKEY_Priority are:
#define PRIORITY_PROP_LOW                   0u
#define PRIORITY_PROP_NORMAL                1u
#define PRIORITY_PROP_HIGH                  2u





// Use the following constants to convert between visual stars and the ratings value:
#define RATING_ONE_STAR_MIN                 1ul
#define RATING_ONE_STAR_SET                 1ul
#define RATING_ONE_STAR_MAX                 12ul

#define RATING_TWO_STARS_MIN                13ul
#define RATING_TWO_STARS_SET                25ul
#define RATING_TWO_STARS_MAX                37ul

#define RATING_THREE_STARS_MIN              38ul
#define RATING_THREE_STARS_SET              50ul
#define RATING_THREE_STARS_MAX              62ul

#define RATING_FOUR_STARS_MIN               63ul
#define RATING_FOUR_STARS_SET               75ul
#define RATING_FOUR_STARS_MAX               87ul

#define RATING_FIVE_STARS_MIN               88ul
#define RATING_FIVE_STARS_SET               99ul
#define RATING_FIVE_STARS_MAX               99ul








// Possible discrete values for PKEY_Sensitivity are:
#define SENSITIVITY_PROP_NORMAL             0u
#define SENSITIVITY_PROP_PERSONAL           1u
#define SENSITIVITY_PROP_PRIVATE            2u
#define SENSITIVITY_PROP_CONFIDENTIAL       3u






// Possible discrete values for PKEY_SharingStatus are:
#define SHARINGSTATUS_NOTSHARED             0ul
#define SHARINGSTATUS_SHARED                1ul
#define SHARINGSTATUS_PRIVATE               2ul



















// Possible discrete values for PKEY_StorageProviderShareStatuses are:
#define STORAGE_PROVIDER_SHARE_STATUS_PRIVATE L"Private"
#define STORAGE_PROVIDER_SHARE_STATUS_SHARED L"Shared"
#define STORAGE_PROVIDER_SHARE_STATUS_PUBLIC L"Public"
#define STORAGE_PROVIDER_SHARE_STATUS_GROUP L"Group"
#define STORAGE_PROVIDER_SHARE_STATUS_OWNER L"Owner"


// Possible discrete values for PKEY_StorageProviderSharingStatus are:
#define STORAGE_PROVIDER_SHARINGSTATUS_NOTSHARED 0ul
#define STORAGE_PROVIDER_SHARINGSTATUS_SHARED 1ul
#define STORAGE_PROVIDER_SHARINGSTATUS_PRIVATE 2ul
#define STORAGE_PROVIDER_SHARINGSTATUS_PUBLIC 3ul
#define STORAGE_PROVIDER_SHARINGSTATUS_SHARED_OWNED 4ul
#define STORAGE_PROVIDER_SHARINGSTATUS_SHARED_COOWNED 5ul
#define STORAGE_PROVIDER_SHARINGSTATUS_PUBLIC_OWNED 6ul
#define STORAGE_PROVIDER_SHARINGSTATUS_PUBLIC_COOWNED 7ul
















//-----------------------------------------------------------------------------
// Devices properties















































// Possible discrete values for PKEY_Devices_Aep_Bluetooth_Le_AddressType are:
#define BLUETOOTH_ADDRESS_TYPE_PUBLIC       0
#define BLUETOOTH_ADDRESS_TYPE_RANDOM       1











































// Possible discrete values for PKEY_Devices_AepService_Bluetooth_CacheMode are:
#define BLUETOOTH_CACHE_MODE_CACHED         0
#define BLUETOOTH_CACHED_MODE_UNCACHED      1




























































































// Possible discrete values for PKEY_Devices_PlaybackState are:
#define PLAYBACKSTATE_UNKNOWN               0
#define PLAYBACKSTATE_STOPPED               1
#define PLAYBACKSTATE_PLAYING               2
#define PLAYBACKSTATE_TRANSITIONING         3
#define PLAYBACKSTATE_PAUSED                4
#define PLAYBACKSTATE_RECORDINGPAUSED       5
#define PLAYBACKSTATE_RECORDING             6
#define PLAYBACKSTATE_NOMEDIA               7
















































//-----------------------------------------------------------------------------
// Document properties


























//-----------------------------------------------------------------------------
// DRM properties







//-----------------------------------------------------------------------------
// GPS properties























































//-----------------------------------------------------------------------------
// History properties


//-----------------------------------------------------------------------------
// Image properties



// Possible discrete values for PKEY_Image_ColorSpace are:
#define IMAGE_COLORSPACE_SRGB               1u
#define IMAGE_COLORSPACE_UNCALIBRATED       0xFFFFu





// Possible discrete values for PKEY_Image_Compression are:
#define IMAGE_COMPRESSION_UNCOMPRESSED      1u
#define IMAGE_COMPRESSION_CCITT_T3          2u
#define IMAGE_COMPRESSION_CCITT_T4          3u
#define IMAGE_COMPRESSION_CCITT_T6          4u
#define IMAGE_COMPRESSION_LZW               5u
#define IMAGE_COMPRESSION_JPEG              6u
#define IMAGE_COMPRESSION_PACKBITS          32773u









//-----------------------------------------------------------------------------
// Journal properties



//-----------------------------------------------------------------------------
// LayoutPattern properties


// Possible discrete values for PKEY_LayoutPattern_ContentViewModeForBrowse are:
#define LAYOUTPATTERN_CVMFB_ALPHA           L"alpha"
#define LAYOUTPATTERN_CVMFB_BETA            L"beta"
#define LAYOUTPATTERN_CVMFB_GAMMA           L"gamma"
#define LAYOUTPATTERN_CVMFB_DELTA           L"delta"


// Possible discrete values for PKEY_LayoutPattern_ContentViewModeForSearch are:
#define LAYOUTPATTERN_CVMFS_ALPHA           L"alpha"
#define LAYOUTPATTERN_CVMFS_BETA            L"beta"
#define LAYOUTPATTERN_CVMFS_GAMMA           L"gamma"
#define LAYOUTPATTERN_CVMFS_DELTA           L"delta"

//-----------------------------------------------------------------------------
// Link properties









// Possible discrete values for PKEY_Link_Status are:
#define LINK_STATUS_RESOLVED                1l
#define LINK_STATUS_BROKEN                  2l






//-----------------------------------------------------------------------------
// Media properties









































//-----------------------------------------------------------------------------
// Message properties


























//-----------------------------------------------------------------------------
// Music properties
























//-----------------------------------------------------------------------------
// Note properties


// Possible discrete values for PKEY_Note_Color are:
#define NOTE_COLOR_BLUE                     0u
#define NOTE_COLOR_GREEN                    1u
#define NOTE_COLOR_PINK                     2u
#define NOTE_COLOR_YELLOW                   3u
#define NOTE_COLOR_WHITE                    4u
#define NOTE_COLOR_LIGHTGREEN               5u


//-----------------------------------------------------------------------------
// Photo properties











// Possible discrete values for PKEY_Photo_Contrast are:
#define PHOTO_CONTRAST_NORMAL               0ul
#define PHOTO_CONTRAST_SOFT                 1ul
#define PHOTO_CONTRAST_HARD                 2ul















// Possible discrete values for PKEY_Photo_ExposureProgram are:
#define PHOTO_EXPOSUREPROGRAM_UNKNOWN       0ul
#define PHOTO_EXPOSUREPROGRAM_MANUAL        1ul
#define PHOTO_EXPOSUREPROGRAM_NORMAL        2ul
#define PHOTO_EXPOSUREPROGRAM_APERTURE      3ul
#define PHOTO_EXPOSUREPROGRAM_SHUTTER       4ul
#define PHOTO_EXPOSUREPROGRAM_CREATIVE      5ul
#define PHOTO_EXPOSUREPROGRAM_ACTION        6ul
#define PHOTO_EXPOSUREPROGRAM_PORTRAIT      7ul
#define PHOTO_EXPOSUREPROGRAM_LANDSCAPE     8ul






// Possible discrete values for PKEY_Photo_Flash are:
#define PHOTO_FLASH_NONE                    0
#define PHOTO_FLASH_FLASH                   1
#define PHOTO_FLASH_WITHOUTSTROBE           5
#define PHOTO_FLASH_WITHSTROBE              7
#define PHOTO_FLASH_FLASH_COMPULSORY        9
#define PHOTO_FLASH_FLASH_COMPULSORY_NORETURNLIGHT 13
#define PHOTO_FLASH_FLASH_COMPULSORY_RETURNLIGHT 15
#define PHOTO_FLASH_NONE_COMPULSORY         16
#define PHOTO_FLASH_NONE_AUTO               24
#define PHOTO_FLASH_FLASH_AUTO              25
#define PHOTO_FLASH_FLASH_AUTO_NORETURNLIGHT 29
#define PHOTO_FLASH_FLASH_AUTO_RETURNLIGHT  31
#define PHOTO_FLASH_NOFUNCTION              32
#define PHOTO_FLASH_FLASH_REDEYE            65
#define PHOTO_FLASH_FLASH_REDEYE_NORETURNLIGHT 69
#define PHOTO_FLASH_FLASH_REDEYE_RETURNLIGHT 71
#define PHOTO_FLASH_FLASH_COMPULSORY_REDEYE 73
#define PHOTO_FLASH_FLASH_COMPULSORY_REDEYE_NORETURNLIGHT 77
#define PHOTO_FLASH_FLASH_COMPULSORY_REDEYE_RETURNLIGHT 79
#define PHOTO_FLASH_FLASH_AUTO_REDEYE       89
#define PHOTO_FLASH_FLASH_AUTO_REDEYE_NORETURNLIGHT 93
#define PHOTO_FLASH_FLASH_AUTO_REDEYE_RETURNLIGHT 95





















// Possible discrete values for PKEY_Photo_GainControl are:
#define PHOTO_GAINCONTROL_NONE              0.0
#define PHOTO_GAINCONTROL_LOWGAINUP         1.0
#define PHOTO_GAINCONTROL_HIGHGAINUP        2.0
#define PHOTO_GAINCONTROL_LOWGAINDOWN       3.0
#define PHOTO_GAINCONTROL_HIGHGAINDOWN      4.0








// Possible discrete values for PKEY_Photo_LightSource are:
#define PHOTO_LIGHTSOURCE_UNKNOWN           0ul
#define PHOTO_LIGHTSOURCE_DAYLIGHT          1ul
#define PHOTO_LIGHTSOURCE_FLUORESCENT       2ul
#define PHOTO_LIGHTSOURCE_TUNGSTEN          3ul
#define PHOTO_LIGHTSOURCE_STANDARD_A        17ul
#define PHOTO_LIGHTSOURCE_STANDARD_B        18ul
#define PHOTO_LIGHTSOURCE_STANDARD_C        19ul
#define PHOTO_LIGHTSOURCE_D55               20ul
#define PHOTO_LIGHTSOURCE_D65               21ul
#define PHOTO_LIGHTSOURCE_D75               22ul







// Possible discrete values for PKEY_Photo_MeteringMode are:
#define PHOTO_METERINGMODE_UNKNOWN          0u
#define PHOTO_METERINGMODE_AVERAGE          1u
#define PHOTO_METERINGMODE_CENTER           2u
#define PHOTO_METERINGMODE_SPOT             3u
#define PHOTO_METERINGMODE_MULTISPOT        4u
#define PHOTO_METERINGMODE_PATTERN          5u
#define PHOTO_METERINGMODE_PARTIAL          6u



// Possible discrete values for PKEY_Photo_Orientation are:
#define PHOTO_ORIENTATION_NORMAL            1u
#define PHOTO_ORIENTATION_FLIPHORIZONTAL    2u
#define PHOTO_ORIENTATION_ROTATE180         3u
#define PHOTO_ORIENTATION_FLIPVERTICAL      4u
#define PHOTO_ORIENTATION_TRANSPOSE         5u
#define PHOTO_ORIENTATION_ROTATE270         6u
#define PHOTO_ORIENTATION_TRANSVERSE        7u
#define PHOTO_ORIENTATION_ROTATE90          8u




// Possible discrete values for PKEY_Photo_PhotometricInterpretation are:
#define PHOTO_PHOTOMETRIC_RGB               2u
#define PHOTO_PHOTOMETRIC_YCBCR             6u



// Possible discrete values for PKEY_Photo_ProgramMode are:
#define PHOTO_PROGRAMMODE_NOTDEFINED        0ul
#define PHOTO_PROGRAMMODE_MANUAL            1ul
#define PHOTO_PROGRAMMODE_NORMAL            2ul
#define PHOTO_PROGRAMMODE_APERTURE          3ul
#define PHOTO_PROGRAMMODE_SHUTTER           4ul
#define PHOTO_PROGRAMMODE_CREATIVE          5ul
#define PHOTO_PROGRAMMODE_ACTION            6ul
#define PHOTO_PROGRAMMODE_PORTRAIT          7ul
#define PHOTO_PROGRAMMODE_LANDSCAPE         8ul




// Possible discrete values for PKEY_Photo_Saturation are:
#define PHOTO_SATURATION_NORMAL             0ul
#define PHOTO_SATURATION_LOW                1ul
#define PHOTO_SATURATION_HIGH               2ul



// Possible discrete values for PKEY_Photo_Sharpness are:
#define PHOTO_SHARPNESS_NORMAL              0ul
#define PHOTO_SHARPNESS_SOFT                1ul
#define PHOTO_SHARPNESS_HARD                2ul











// Possible discrete values for PKEY_Photo_WhiteBalance are:
#define PHOTO_WHITEBALANCE_AUTO             0ul
#define PHOTO_WHITEBALANCE_MANUAL           1ul


//-----------------------------------------------------------------------------
// PropGroup properties




















//-----------------------------------------------------------------------------
// PropList properties















//-----------------------------------------------------------------------------
// RecordedTV properties

















//-----------------------------------------------------------------------------
// Search properties



















//-----------------------------------------------------------------------------
// Shell properties








// Possible discrete values for PKEY_Shell_SFGAOFlagsStrings are:
#define SFGAOSTR_FILESYS                    L"filesys"               // SFGAO_FILESYSTEM
#define SFGAOSTR_FILEANC                    L"fileanc"               // SFGAO_FILESYSANCESTOR
#define SFGAOSTR_STORAGEANC                 L"storageanc"               // SFGAO_STORAGEANCESTOR
#define SFGAOSTR_STREAM                     L"stream"               // SFGAO_STREAM
#define SFGAOSTR_LINK                       L"link"               // SFGAO_LINK
#define SFGAOSTR_HIDDEN                     L"hidden"               // SFGAO_HIDDEN
#define SFGAOSTR_SUPERHIDDEN                L"superhidden"               // SFGAO_SUPERHIDDEN
#define SFGAOSTR_FOLDER                     L"folder"               // SFGAO_FOLDER
#define SFGAOSTR_NONENUM                    L"nonenum"               // SFGAO_NONENUMERATED
#define SFGAOSTR_BROWSABLE                  L"browsable"               // SFGAO_BROWSABLE
#define SFGAOSTR_SYSTEM                     L"system"               // SFGAO_SYSTEM
#define SFGAOSTR_PLACEHOLDER                L"placeholder"               // SFGAO_PLACEHOLDER



//-----------------------------------------------------------------------------
// Software properties


//  Name:     System.AppUserModel.ID -- PKEY_AppUserModel_ID
//  Type:     String -- VT_LPWSTR  (For variants: VT_BSTR)
//  FormatID: {9F4C2855-9F79-4B39-A8D0-E1D42DE1D5F3}, 5
DEFINE_PROPERTYKEY(PKEY_AppUserModel_ID, 0x9F4C2855, 0x9F79, 0x4B39, 0xA8, 0xD0, 0xE1, 0xD4, 0x2D, 0xE1, 0xD5, 0xF3, 5);
#define INIT_PKEY_AppUserModel_ID { { 0x9F4C2855, 0x9F79, 0x4B39, 0xA8, 0xD0, 0xE1, 0xD4, 0x2D, 0xE1, 0xD5, 0xF3 }, 5 }








// Possible discrete values for PKEY_AppUserModel_StartPinOption are:
#define APPUSERMODEL_STARTPINOPTION_DEFAULT 0ul
#define APPUSERMODEL_STARTPINOPTION_NOPINONINSTALL 1ul
#define APPUSERMODEL_STARTPINOPTION_USERPINNED 2ul





//-----------------------------------------------------------------------------
// Sync properties









// Possible discrete values for PKEY_Sync_HandlerType are:
#define SYNC_HANDLERTYPE_OTHER              0ul
#define SYNC_HANDLERTYPE_PROGRAMS           1ul
#define SYNC_HANDLERTYPE_DEVICES            2ul
#define SYNC_HANDLERTYPE_FOLDERS            3ul
#define SYNC_HANDLERTYPE_WEBSERVICES        4ul
#define SYNC_HANDLERTYPE_COMPUTERS          5ul






// Possible discrete values for PKEY_Sync_State are:
#define SYNC_STATE_NOTSETUP                 0ul
#define SYNC_STATE_SYNCNOTRUN               1ul
#define SYNC_STATE_IDLE                     2ul
#define SYNC_STATE_ERROR                    3ul
#define SYNC_STATE_PENDING                  4ul
#define SYNC_STATE_SYNCING                  5ul


//-----------------------------------------------------------------------------
// Task properties




//-----------------------------------------------------------------------------
// Video properties


















//-----------------------------------------------------------------------------
// Volume properties




//-----------------------------------------------------------------------------
// Deprecated property key names

#define PKEY_Devices_Category_Desc_Singular            PKEY_Devices_Category
#define PKEY_Devices_CategoryGroup_Desc                PKEY_Devices_CategoryGroup
#define PKEY_Devices_Category_Desc_Plural              PKEY_Devices_CategoryPlural
#define PKEY_Devices_IsConnected                       PKEY_Devices_Connected
#define PKEY_Devices_IsDefaultDevice                   PKEY_Devices_IsDefault
#define PKEY_Devices_IsNetworkDevice                   PKEY_Devices_IsNetworkConnected
#define PKEY_Devices_IsSharedDevice                    PKEY_Devices_IsShared
#define PKEY_Devices_IsLocalMachine                    PKEY_Devices_LocalMachine
#define PKEY_Devices_Notification_LowBattery           PKEY_Devices_Notifications_LowBattery
#define PKEY_Devices_Notification_MissedCall           PKEY_Devices_Notifications_MissedCall
#define PKEY_Devices_Notification_NewMessage           PKEY_Devices_Notifications_NewMessage
#define PKEY_Devices_Notification_NewVoicemail         PKEY_Devices_Notifications_NewVoicemail
#define PKEY_Devices_Notification_StorageFull          PKEY_Devices_Notifications_StorageFull
#define PKEY_Devices_Notification_StorageFullLinkText  PKEY_Devices_Notifications_StorageFullLinkText
#define PKEY_Devices_IsNotWorkingProperly              PKEY_Devices_NotWorkingProperly
#define PKEY_Devices_IsPaired                          PKEY_Devices_Paired

#endif  /* _INC_PROPKEY */
